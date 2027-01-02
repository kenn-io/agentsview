package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"go.kenn.io/agentsview/internal/db"
)

// SchemaVersion is recorded in sync_metadata after EnsureSchema. Columns
// added later ship as ADD COLUMN IF NOT EXISTS entries in the table specs,
// so an older mirror upgrades in place; the version tells operators and
// status output which shape a mirror has. Version 11 converts string columns
// with few distinct values to LowCardinality (see upgradeColumns).
// Version 12 moves pricing metadata out of model_pricing (see
// movePricingMeta) and stores pricing times as timestamps (see
// typePricingTimes). Version 13 records launcher-link provenance. Version 14
// adds the fork source of a session. Version 15 records direct skill uses.
// Version 16 defaults large transcript columns to ZSTD(3). Version 17 records
// message rows checkpoints on session rows.
const SchemaVersion = 17

// Metadata keys shared by every archive that pushes into the mirror.
const (
	schemaVersionKey     = "agentsview_schema_version"
	sourceDataVersionKey = "agentsview_source_data_version"
)

// Per-archive metadata key bases; see archiveMetadataKey.
const (
	lastPushCutoffKeyBase           = "agentsview_last_push_cutoff"
	lastPushAtKeyBase               = "agentsview_last_push_at"
	lastPushMachineKeyBase          = "agentsview_last_push_machine"
	pushScopeKeyBase                = "agentsview_push_scope"
	deletionRevisionKeyBase         = "agentsview_deletion_revision"
	identityRevisionKeyBase         = "agentsview_identity_revision"
	mappingRevisionKeyBase          = "agentsview_mapping_revision"
	curationFingerprintKeyBase      = "agentsview_curation_fingerprint"
	curationLocalFingerprintKeyBase = "agentsview_curation_local_fingerprint"
	sessionClaimKeyPrefix           = "agentsview_session_claim:"
	cursorUsageMaxIDKeyBase         = "agentsview_cursor_usage_max_id_v2"
	cursorConvMaxIDKeyBase          = "agentsview_cursor_conversation_max_id_v1"
	usageSnapshotReadyKeyBase       = "agentsview_usage_snapshot_ready"
	commitLinksReadyKeyBase         = "agentsview_commit_links_ready_v3"
	messageDialogueReadyKeyBase     = "agentsview_message_dialogue_ready"
	storedCountRepairKeyBase        = "agentsview_stored_message_count_repair"
	launcherRowsReadyKeyBase        = "agentsview_launcher_rows_ready"
	databaseIDKeyBase               = "agentsview_source_database_id"
	fullPushRunKeyBase              = "agentsview_full_push_run"
	versionFloorKeyBase             = "agentsview_version_floor"
)

// archiveMetadataKey scopes a sync_metadata key to one source archive so
// several machines can push into one database without overwriting each
// other's cursors.
func archiveMetadataKey(base, archiveID string) string {
	return base + ":" + archiveID
}

const (
	tString        = "String"
	tNullString    = "Nullable(String)"
	tInt           = "Int64"
	tNullInt       = "Nullable(Int64)"
	tFloat         = "Float64"
	tNullFloat     = "Nullable(Float64)"
	tBool          = "Bool"
	tTime          = "DateTime64(6, 'UTC')"
	tNullTime      = "Nullable(DateTime64(6, 'UTC'))"
	tVersion       = "UInt64"
	tFloatArray    = "Array(Float32)"
	tFloat64Array  = "Array(Float64)"
	tLowString     = "LowCardinality(String)"
	tStringArray   = "Array(String)"
	pushVersionCol = "push_version"
)

type columnSpec struct {
	name string
	typ  string
	// def is an optional DEFAULT expression. Empty uses the type default.
	def   string
	codec string
}

func (c columnSpec) ddl() string {
	ddl := c.name + " " + c.typ
	if c.def != "" {
		ddl += " DEFAULT " + c.def
	}
	if c.codec != "" {
		ddl += " " + c.codec
	}
	return ddl
}

// indexSpec is a data skipping index.
type indexSpec struct {
	name string
	expr string
	typ  string
}

// definition is the index clause after the INDEX keyword.
func (i indexSpec) definition() string {
	return i.name + " " + i.expr + " TYPE " + i.typ + " GRANULARITY 1"
}

type tableSpec struct {
	name    string
	columns []columnSpec
	indexes []indexSpec
	orderBy []string
	// partitionBy is the partition key expression, empty for none.
	partitionBy string
}

func (t tableSpec) createSQL() string {
	cols := make([]string, 0, len(t.columns)+1)
	for _, c := range t.columns {
		cols = append(cols, c.ddl())
	}
	cols = append(cols, pushVersionCol+" "+tVersion)
	for _, i := range t.indexes {
		cols = append(cols, "INDEX "+i.definition())
	}
	return "CREATE TABLE IF NOT EXISTS " + t.name + " (\n\t" +
		strings.Join(cols, ",\n\t") + "\n) ENGINE = ReplacingMergeTree(" +
		pushVersionCol + ")" + t.partitionSQL() + " ORDER BY (" + strings.Join(t.orderBy, ", ") + ")"
}

func (t tableSpec) partitionSQL() string {
	if t.partitionBy == "" {
		return ""
	}
	return " PARTITION BY " + t.partitionBy
}

func (t tableSpec) addColumnSQL(c columnSpec) string {
	return "ALTER TABLE " + t.name + " ADD COLUMN IF NOT EXISTS " + c.ddl()
}

// sessionIDTailIndex lets FindSessionIDsByRawSuffix read only the granules
// whose IDs share the requested tail. Tails are near-unique, so a bloom
// filter per granule rejects almost every other granule.
var sessionIDTailIndex = indexSpec{
	name: "id_tail",
	expr: chSessionIDTailExpr,
	typ:  "bloom_filter(0.01)",
}

// sessionParentIDIndex lets child-session and tree-marker lookups skip
// granules that contain none of the requested parent_session_id values.
// Most sessions have NULL parent_session_id and descendant walks batch
// parent_session_id IN (...) per BFS level, so 0.001 keeps false positives
// low even for multi-parent batches while staying compact on disk.
var sessionParentIDIndex = indexSpec{
	name: "parent_session_id",
	expr: "parent_session_id",
	typ:  "bloom_filter(0.001)",
}

func col(name, typ string) columnSpec { return columnSpec{name: name, typ: typ} }

func zstdString(name string) columnSpec {
	return columnSpec{name: name, typ: tString, codec: "CODEC(ZSTD(3))"}
}

func colDefault(name, typ, def string) columnSpec {
	return columnSpec{name: name, typ: typ, def: def}
}

var pricingRateColumns = []columnSpec{
	col("input_microdollars_per_mtok", tInt),
	col("output_microdollars_per_mtok", tInt),
	col("cache_creation_microdollars_per_mtok", tInt),
	col("cache_creation_1h_microdollars_per_mtok", tInt),
	col("cache_read_microdollars_per_mtok", tInt),
	col("updated_at", tNullTime),
}

var projectIdentityColumns = []columnSpec{
	col("project", tString),
	col("machine", tString),
	col("root_path", tString),
	col("git_remote", tString),
	col("git_remote_name", tString),
	col("repository_path", tString),
	col("worktree_name", tString),
	col("worktree_root_path", tString),
	colDefault("worktree_relationship", tString, "'unknown'"),
	colDefault("checkout_state", tString, "'unknown'"),
	col("git_branch", tString),
	colDefault("remote_resolution", tString, "'unknown'"),
	col("remote_candidate_count", tInt),
	col("observed_at", tNullTime),
	col("normalized_remote", tString),
	col("key_source", tString),
	col("key", tString),
}

func concatColumns(groups ...[]columnSpec) []columnSpec {
	var out []columnSpec
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// mirrorTables lists every mirrored table. Order matters only for
// readability; every table is created independently.
var mirrorTables = []tableSpec{
	{
		name:    "sync_metadata",
		columns: []columnSpec{col("key", tString), col("value", tString)},
		orderBy: []string{"key"},
	},
	{
		name:    "source_archives",
		columns: []columnSpec{col("source_archive_id", tString), col("source_archive_salt", tString)},
		orderBy: []string{"source_archive_id"},
	},
	{
		name: "sessions",
		columns: []columnSpec{
			col("id", tString),
			col("project", tString),
			col("project_assigned", tBool),
			colDefault("machine", tLowString, "'local'"),
			colDefault("agent", tLowString, "'claude'"),
			col("agent_label", tString),
			col("entrypoint", tLowString),
			col("session_kind", tLowString),
			col("first_message", tNullString),
			col("display_name", tNullString),
			col("session_name", tNullString),
			col("started_at", tNullTime),
			col("ended_at", tNullTime),
			col("message_count", tInt),
			col("user_message_count", tInt),
			col("file_path", tNullString),
			col("file_size", tNullInt),
			col("file_mtime", tNullInt),
			col("file_inode", tNullInt),
			col("file_device", tNullInt),
			col("file_hash", tNullString),
			col("local_modified_at", tNullTime),
			colDefault("transcript_revision", tString, "'0'"),
			col("parent_session_id", tNullString),
			col("relationship_type", tLowString),
			col("is_launched", "Nullable(Bool)"),
			col("total_output_tokens", tInt),
			col("peak_context_tokens", tInt),
			col("has_total_output_tokens", tBool),
			col("has_peak_context_tokens", tBool),
			col("is_automated", tBool),
			col("tool_failure_signal_count", tInt),
			col("tool_retry_count", tInt),
			col("edit_churn_count", tInt),
			col("consecutive_failure_max", tInt),
			colDefault("outcome", tLowString, "'unknown'"),
			colDefault("outcome_confidence", tLowString, "'low'"),
			col("ended_with_role", tLowString),
			col("final_failure_streak", tInt),
			col("signals_pending_since", tNullString),
			col("compaction_count", tInt),
			col("mid_task_compaction_count", tInt),
			col("context_pressure_max", tNullFloat),
			col("health_score", tNullInt),
			col("health_grade", tNullString),
			col("has_tool_calls", tBool),
			col("has_context_data", tBool),
			col("quality_signal_version", tInt),
			col("short_prompt_count", tInt),
			col("unstructured_start", tBool),
			col("missing_success_criteria_count", tInt),
			col("missing_verification_count", tInt),
			col("duplicate_prompt_count", tInt),
			col("no_code_context_count", tInt),
			col("runaway_tool_loop_count", tInt),
			col("data_version", tInt),
			col("cwd", tString),
			col("git_branch", tString),
			col("source_session_id", tString),
			col("forked_from_session_id", tString),
			col("source_version", tString),
			col("group_key", tString),
			col("transcript_fidelity", tLowString),
			col("parser_malformed_lines", tInt),
			col("is_truncated", tBool),
			col("deleted_at", tNullTime),
			col("deletion_cause", tNullString),
			col("created_at", tNullTime),
			col("termination_status", tNullString),
			col("secret_leak_count", tInt),
			col("secrets_rules_version", tString),
			// pr_links holds db.EncodePRLinks text ('' when none), the same
			// form SQLite stores, so the shared PR filter reads one shape.
			col("pr_links", tString),
			// labels mirrors the SQLite session_labels rows, sorted.
			col("labels", tStringArray),
			col("last_message_at", tNullTime),
			col("agentsview_push_fingerprint", tString),
			col("source_archive_id", tLowString),
			col("stored_message_count", tNullInt),
			// Dashboard facts: per-session counts push derives from the
			// messages it writes, valid only on rows whose
			// dashboard_facts_version is dashboardFactsVersion. See
			// dashboard_facts.go.
			col("dashboard_facts_version", tInt),
			col("fact_user_messages", tInt),
			col("fact_assistant_messages", tInt),
			col("fact_thinking_messages", tInt),
			col("fact_tool_use_messages", tInt),
			col("fact_tool_calls", tInt),
			col("fact_frustration_markers", tInt),
			col("fact_velocity_messages", tInt),
			col("fact_velocity_turn_cycles", tFloat64Array),
			col("fact_velocity_first_response", tNullFloat),
			col("fact_velocity_active_seconds", tFloat),
			col("fact_velocity_assistant_chars", tInt),
			// agentsview_content_fingerprint hashes what a push writes for
			// the session outside the session row (see contentFingerprint).
			// Rows written before the column existed hold ''.
			col("agentsview_content_fingerprint", tString),
			// content_version is the oldest push version among the session's
			// current dependent rows. A push that finds them unchanged
			// rewrites only the session row and keeps this value, and a push
			// that appends messages keeps it too, so reads that pair
			// dependent rows with their session accept rows at or above it.
			// Rows written before the column existed read it from
			// push_version.
			colDefault("content_version", tVersion, pushVersionCol),
			// agentsview_message_rows_fingerprint hashes the message, tool
			// call, result event, and image text rows stored for the
			// session (see messageRowsFingerprints), so a later push can
			// tell that those rows are a prefix of the local session and
			// append only the rest. Rows written before the column existed
			// hold '' and get a full rewrite when their content changes.
			col("agentsview_message_rows_fingerprint", tString),
			// agentsview_leading_message_rows_fingerprint hashes the same
			// rows without the last stored message's, so a push can keep the
			// rest when only that message changed, as when its tool call got
			// its result. Rows written before the column existed hold ''.
			col("agentsview_leading_message_rows_fingerprint", tString),
			// agentsview_message_rows_checkpoints hashes the same rows for
			// each shorter run of leading messages in hashedCounts, so a push
			// can keep the rows before a message that changed earlier in
			// the session. Rows written before the column existed hold [].
			{name: "agentsview_message_rows_checkpoints", typ: tStringArray, codec: "CODEC(ZSTD(3))"},
			// rows_version is the newest push version among the session's
			// current dependent rows. A push that rewrites only the session
			// row keeps it, so rows another push wrote after it stay
			// recognizable as unpublished; see keptRowsPublished. Rows
			// written before the column existed read it from push_version.
			colDefault("rows_version", tVersion, pushVersionCol),
		},
		indexes: []indexSpec{sessionIDTailIndex, sessionParentIDIndex},
		orderBy: []string{"id"},
	},
	{
		name: "messages",
		columns: []columnSpec{
			col("id", tInt),
			col("session_id", tString),
			col("ordinal", tInt),
			col("role", tLowString),
			zstdString("content"),
			col("thinking_text", tString),
			col("dialogue_text", tNullString),
			col("timestamp", tNullTime),
			col("has_thinking", tBool),
			col("has_tool_use", tBool),
			col("content_length", tInt),
			col("is_system", tBool),
			col("model", tLowString),
			col("reasoning_effort", tLowString),
			col("token_usage", tString),
			col("context_tokens", tInt),
			col("output_tokens", tInt),
			col("provider_id", tLowString),
			col("has_context_tokens", tBool),
			col("has_output_tokens", tBool),
			col("claude_message_id", tString),
			col("claude_request_id", tString),
			col("source_type", tLowString),
			col("source_subtype", tLowString),
			col("prompt_source", tLowString),
			col("direct_skills", tString),
			col("source_uuid", tString),
			col("source_parent_uuid", tString),
			col("is_sidechain", tBool),
			col("is_compact_boundary", tBool),
		},
		indexes: []indexSpec{
			textIndex("dialogue_pieces_v2", "COALESCE(dialogue_text, content)"),
			textIndex("thinking_pieces_v2", "thinking_text"),
		},
		orderBy: []string{"session_id", "ordinal"},
	},
	{
		name: "usage_events",
		columns: []columnSpec{
			col("id", tInt),
			col("session_id", tString),
			col("message_ordinal", tNullInt),
			col("source", tLowString),
			col("model", tLowString),
			col("provider_id", tLowString),
			col("input_tokens", tInt),
			col("output_tokens", tInt),
			col("cache_creation_input_tokens", tInt),
			col("cache_read_input_tokens", tInt),
			col("reasoning_tokens", tInt),
			col("cost_microdollars", tNullInt),
			col("cost_status", tLowString),
			col("cost_source", tLowString),
			col("occurred_at", tNullTime),
			col("dedup_key", tString),
		},
		orderBy: []string{"session_id", "id"},
	},
	{
		// One row per session, the latest push winning. Times and groups
		// stay the archive's text so every backend returns the same values.
		name: "session_plan_usage",
		columns: []columnSpec{
			col("session_id", tString),
			col("has_plan_usage", tBool),
			col("data_as_of", tNullString),
			col("data_status", tString),
			col("usage_source", tString),
			col("weekly_percent", tNullFloat),
			col("five_hour_percent", tNullFloat),
			col("credits", tNullString),
			colDefault("groups_json", tString, "'[]'"),
			col("is_final", tBool),
			col("outcome_kind", tString),
			col("outcome_at", tNullString),
			col("counted_under", tString),
			col("has_coverage", tBool),
			col("last_capture_at", tNullString),
			col("uncaptured_turns", tInt),
		},
		orderBy: []string{"session_id"},
	},
	{
		// One row per session, the latest push winning: the usage total
		// the agent recorded for the whole session. Usage reads never
		// include it; models stay the archive's JSON text.
		name: "session_usage_totals",
		columns: []columnSpec{
			col("session_id", tString),
			col("source", tString),
			col("subagent_scope", tString),
			col("cost_microdollars", tNullInt),
			col("incomplete", tBool),
			colDefault("models_json", tString, "'[]'"),
		},
		orderBy: []string{"session_id"},
	},
	{
		name: "cursor_usage_events",
		columns: []columnSpec{
			col("id", tInt),
			colDefault("agent", tString, "'cursor'"),
			col("occurred_at", tNullTime),
			col("model", tString),
			col("kind", tString),
			col("input_tokens", tInt),
			col("output_tokens", tInt),
			col("cache_write_tokens", tInt),
			col("cache_read_tokens", tInt),
			col("charged_microdollars", tInt),
			col("cursor_token_fee_microdollars", tInt),
			col("user_id", tString),
			col("user_email", tString),
			col("is_headless", tBool),
			col("dedup_key", tString),
		},
		orderBy: []string{"dedup_key", "id"},
	},
	{
		name: "cursor_usage_conversations",
		columns: []columnSpec{
			col("id", tInt),
			colDefault("agent", tString, "'cursor'"),
			col("occurred_at", tNullTime),
			col("model", tString),
			col("kind", tString),
			col("input_tokens", tInt),
			col("output_tokens", tInt),
			col("cache_write_tokens", tInt),
			col("cache_read_tokens", tInt),
			col("charged_microdollars", tInt),
			col("cursor_token_fee_microdollars", tInt),
			col("user_id", tString),
			col("user_email", tString),
			col("is_headless", tBool),
			col("dedup_key", tString),
			col("fingerprint", tString),
		},
		orderBy: []string{"dedup_key", "id"},
	},
	{
		name:    "model_pricing",
		columns: concatColumns([]columnSpec{col("model_pattern", tString)}, pricingRateColumns),
		orderBy: []string{"model_pattern"},
	},
	{
		name: "model_pricing_bands",
		columns: concatColumns(
			[]columnSpec{col("model_pattern", tString), col("above_input_tokens", tInt)},
			pricingRateColumns,
		),
		orderBy: []string{"model_pattern", "above_input_tokens"},
	},
	{
		name: "genai_pricing",
		columns: []columnSpec{
			colDefault("singleton", tInt, "1"),
			col("version", tString),
			col("source_ref", tString),
			col("source", tString),
			col("data_json", tString),
			col("updated_at", tNullTime),
		},
		orderBy: []string{"singleton"},
	},
	{
		name:    "pricing_meta",
		columns: []columnSpec{col("key", tString), col("value", tString)},
		orderBy: []string{"key"},
	},
	{
		// usage_event_prices holds what Go priced for one distinct set of
		// normalized usage inputs under one pricing digest. price_key is
		// computed by chUsagePriceKeySQL, never in Go, so the usage reader's
		// join matches by construction. Each digest is its own partition,
		// so a push drops a digest no one uses without rewriting the rest.
		name: "usage_event_prices",
		columns: []columnSpec{
			col("pricing_digest", tString),
			col("price_key", tString),
			col("token_cost_microdollars", tInt),
			col("cache_savings_microdollars", tInt),
			col("billed_context_id", tString),
			col("unbilled_context_id", tString),
			col("request_scoped", tBool),
			col("band_above_input_tokens", tInt),
			col("price_error", tString),
			col("priced", tInt),
		},
		orderBy:     []string{"pricing_digest", "price_key"},
		partitionBy: "pricing_digest",
	},
	{
		name: "usage_price_contexts",
		columns: []columnSpec{
			col("pricing_digest", tString),
			col("context_id", tString),
			col("context_json", tString),
		},
		orderBy:     []string{"pricing_digest", "context_id"},
		partitionBy: "pricing_digest",
	},
	{
		// usage_price_models lists the model identities the pricing digest
		// covers. A push registers a model only after pricing the whole
		// mirror under the digest that includes it. Until then the model
		// is pending, which tells the next push to adopt it if this one
		// stops first.
		name: "usage_price_models",
		columns: []columnSpec{
			col("provider_id", tString),
			col("model", tString),
			col("price_model", tString),
			col("pending", tBool),
		},
		orderBy: []string{"provider_id", "model", "price_model"},
	},
	{
		name: "source_project_identity_observations",
		columns: concatColumns(
			[]columnSpec{col("source_archive_id", tString), col("source_archive_salt", tString)},
			projectIdentityColumns,
		),
		orderBy: []string{"source_archive_id", "project", "machine", "root_path", "git_remote"},
	},
	{
		name: "source_session_project_identity_snapshots",
		columns: concatColumns(
			[]columnSpec{
				col("source_archive_id", tString),
				col("source_database_generation", tString),
				col("source_session_id", tString),
			},
			projectIdentityColumns,
		),
		orderBy: []string{"source_archive_id", "source_database_generation", "source_session_id"},
	},
	{
		name: "source_worktree_project_mappings",
		columns: []columnSpec{
			col("source_archive_id", tString),
			col("machine", tString),
			col("path_prefix", tString),
			colDefault("layout", tString, "'explicit'"),
			col("project", tString),
			col("original_project", tString),
			colDefault("enabled", tBool, "true"),
			col("updated_at", tString),
			col("pattern", tString),
		},
		orderBy: []string{"source_archive_id", "machine", "path_prefix"},
	},
	{
		name: "tool_calls",
		columns: []columnSpec{
			col("message_id", tInt),
			col("message_ordinal", tInt),
			col("session_id", tString),
			col("tool_name", tLowString),
			col("observed_outcome", tNullString),
			col("observed_repeat", tNullString),
			col("sequence_ending", tNullString),

			col("category", tLowString),
			col("call_index", tInt),
			col("tool_use_id", tString),
			zstdString("input_json"),
			col("skill_name", tLowString),
			col("result_content_length", tInt),
			col("result_content", tString),
			col("subagent_session_id", tString),
			col("file_path", tString),
			// The parent message's timestamp and model, copied at push so
			// tool analytics need not join messages. message_facts marks
			// rows that carry them; older rows read the message instead.
			col("message_timestamp", tNullTime),
			// A mirror holds a few dozen model names across millions of calls.
			col("message_model", tLowString),
			col("message_facts", tBool),
		},
		indexes: []indexSpec{textIndex("input_pieces_v2", "input_json"), textIndex("result_pieces_v2", "result_content")},
		orderBy: []string{"session_id", "message_ordinal", "call_index"},
	},
	{
		name: "tool_result_events",
		columns: []columnSpec{
			col("session_id", tString),
			col("tool_call_message_ordinal", tInt),
			col("call_index", tInt),
			col("tool_use_id", tString),
			col("agent_id", tString),
			col("subagent_session_id", tString),
			col("source", tLowString),
			col("status", tLowString),
			zstdString("content"),
			col("content_length", tInt),
			col("timestamp", tNullTime),
			col("event_index", tInt),
		},
		indexes: []indexSpec{textIndex("content_pieces_v2", "content")},
		orderBy: []string{"session_id", "tool_call_message_ordinal", "call_index", "event_index"},
	},
	// SHA leads the sparse primary index; the pair identifies one session link.
	{
		name: "commit_links",
		columns: []columnSpec{
			col("session_id", tString), col("sha", tString),
			col("branch", tString), col("subject", tString), col("repository", tString), col("origin", tString),
			col("message_ordinal", tInt), col("call_index", tInt), col("tool_use_id", tString),
			col("committed_at", tString), col("turn_ordinal", tNullInt), col("turn_text", tString),
			col("project", tString), col("retained", tBool),
		},
		orderBy: []string{"sha", "session_id"},
	},
	// image_text holds each successful image extraction at its portable
	// source location; a processor change replaces the row under a new key.
	{
		name: "image_text",
		columns: []columnSpec{
			col("session_id", tString), col("source_kind", tLowString),
			col("message_ordinal", tInt), col("call_index", tInt),
			col("event_index", tInt), col("image_index", tInt),
			col("image_hash", tString), col("processor", tString),
			col("provider", tString), col("model", tString),
			col("revision", tString), col("text", tString),
		},
		indexes: []indexSpec{textIndex("text_pieces_v2", "text")},
		orderBy: []string{"session_id", "source_kind", "message_ordinal", "call_index", "event_index", "image_index", "processor"},
	},
	{
		name: "retained_commit_links",
		columns: []columnSpec{
			col("source_archive_id", tString), col("session_id", tString), col("sha", tString),
			col("branch", tString), col("subject", tString), col("repository", tString), col("origin", tString),
			col("message_ordinal", tInt), col("call_index", tInt), col("tool_use_id", tString),
			col("committed_at", tString),
		},
		orderBy: []string{"source_archive_id", "sha", "session_id"},
	},
	{
		name: "secret_findings",
		columns: []columnSpec{
			col("session_id", tString),
			// finding_index is the finding's position in the session's local
			// finding list; SQLite findings carry no id of their own.
			col("finding_index", tInt),
			col("rule_name", tString),
			col("confidence", tString),
			col("location_kind", tString),
			col("message_ordinal", tInt),
			col("call_index", tNullInt),
			col("event_index", tNullInt),
			col("match_start", tInt),
			col("match_end", tInt),
			col("match_index", tInt),
			col("redacted_match", tString),
			col("rules_version", tString),
			col("created_at", tNullTime),
		},
		orderBy: []string{"session_id", "finding_index"},
	},
	// Vector tables mirror the local vectors.db export (see vector_push.go).
	// A generation is keyed by its config fingerprint: ClickHouse has no
	// serial ids, and the fingerprint is what a serving process matches on.
	{
		name: "vector_generations",
		columns: []columnSpec{
			col("fingerprint", tString),
			col("model", tString),
			col("dimension", tInt),
			col("created_at", tNullTime),
		},
		orderBy: []string{"fingerprint"},
	},
	{
		name: "vector_documents",
		columns: []columnSpec{
			col("doc_key", tString),
			col("session_id", tString),
			col("source_uuid", tString),
			col("ordinal", tInt),
			col("ordinal_end", tInt),
			col("subordinate", tBool),
			colDefault("offsets", tString, "'[]'"),
			col("content", tString),
			col("content_hash", tString),
		},
		orderBy: []string{"doc_key"},
	},
	{
		// session_id is denormalized so a session's chunks delete in one
		// statement without a subquery over vector_documents.
		name: "vector_chunks",
		columns: []columnSpec{
			col("generation_fingerprint", tString),
			col("doc_key", tString),
			col("chunk_index", tInt),
			col("session_id", tString),
			col("embedding", tFloatArray),
		},
		orderBy: []string{"generation_fingerprint", "doc_key", "chunk_index"},
	},
	{
		name: "vector_push_state",
		columns: []columnSpec{
			col("source_archive_id", tString),
			col("generation_fingerprint", tString),
			col("session_id", tString),
			col("doc_agg_hash", tString),
		},
		orderBy: []string{"source_archive_id", "generation_fingerprint", "session_id"},
	},
	{
		name:    "starred_sessions",
		columns: []columnSpec{col("session_id", tString), col("created_at", tNullTime)},
		orderBy: []string{"session_id"},
	},
	{
		name: "pinned_messages",
		columns: []columnSpec{
			col("id", tInt),
			col("session_id", tString),
			col("message_id", tInt),
			col("ordinal", tInt),
			col("source_uuid", tString),
			col("note", tNullString),
			col("created_at", tNullTime),
		},
		orderBy: []string{"session_id", "message_id"},
	},
}

func tableByName(name string) (tableSpec, bool) {
	for _, t := range mirrorTables {
		if t.name == name {
			return t, true
		}
	}
	return tableSpec{}, false
}

// EnsureSchema creates the mirror database and every table, adds columns
// missing from older mirrors, and records the schema version. It opens two
// short-lived connections: one to the bootstrap database for CREATE DATABASE,
// then one to the mirror database for the tables.
func EnsureSchema(ctx context.Context, t Target) error {
	conn, err := ensureSchemaOpen(ctx, t)
	if err != nil {
		return err
	}
	return conn.Close()
}

// ensureSchemaOpen creates the mirror database if missing, opens a connection
// to it, runs EnsureSchemaOn, and returns that connection for reuse.
func ensureSchemaOpen(ctx context.Context, t Target) (*sql.DB, error) {
	database, err := t.DatabaseName()
	if err != nil {
		return nil, err
	}
	admin, err := OpenForAdmin(ctx, t)
	if err != nil {
		return nil, err
	}
	_, err = admin.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+database)
	admin.Close()
	if err != nil {
		return nil, fmt.Errorf("creating clickhouse database %s: %w", database, err)
	}
	conn, err := Open(ctx, t)
	if err != nil {
		return nil, err
	}
	if err := EnsureSchemaOn(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// EnsureSchemaOn creates missing tables and columns on an open mirror
// connection and records SchemaVersion.
func EnsureSchemaOn(ctx context.Context, conn *sql.DB) error {
	if err := repartitionCacheTables(ctx, conn); err != nil {
		return err
	}
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return err
	}
	existingIndexes, err := readSkipIndexes(ctx, conn)
	if err != nil {
		return err
	}
	for _, t := range mirrorTables {
		cols, ok := existing[t.name]
		if !ok {
			if err := execIndexDDL(ctx, conn, t.createSQL()); err != nil {
				return fmt.Errorf("creating clickhouse table %s: %w", t.name, err)
			}
			continue
		}
		for _, c := range t.columns {
			if _, has := cols[c.name]; has {
				continue
			}
			if _, err := conn.ExecContext(ctx, t.addColumnSQL(c)); err != nil {
				return fmt.Errorf("adding clickhouse column %s.%s: %w", t.name, c.name, err)
			}
		}
		if err := upgradeColumns(ctx, conn, t.name, cols, t.columns); err != nil {
			return err
		}
		if err := addSkipIndexes(ctx, conn, t, existingIndexes[t.name]); err != nil {
			return err
		}
	}
	if err := ensureUsageMessages(ctx, conn, existing["usage_messages"]); err != nil {
		return err
	}
	if err := movePricingMeta(ctx, conn); err != nil {
		return err
	}
	if err := typePricingTimes(ctx, conn); err != nil {
		return err
	}
	for _, i := range retiredSkipIndexes {
		if _, has := existingIndexes[i.table][i.name]; !has {
			continue
		}
		if err := dropSkipIndex(ctx, conn, i.table, i.name); err != nil {
			return err
		}
	}
	if err := ensureTerminalEventSnapshots(ctx, conn); err != nil {
		return err
	}
	if err := ensureUsageSessionSnapshots(ctx, conn); err != nil {
		return err
	}
	if err := dedupeStoredDialogue(ctx, conn); err != nil {
		return err
	}
	return writeMetadata(ctx, conn, map[string]string{
		schemaVersionKey:     strconv.Itoa(SchemaVersion),
		sourceDataVersionKey: strconv.Itoa(db.CurrentDataVersion()),
	})
}

// movePricingMeta moves pricing metadata out of model_pricing. Mirrors
// before schema version 12 kept the OpenRouter ownership list as a
// model_pricing row whose pattern starts with "_", with the list in
// updated_at. Each moved row keeps its push_version, so a value a newer
// push already wrote to pricing_meta still wins.
func movePricingMeta(ctx context.Context, conn *sql.DB) error {
	var rows uint64
	if err := conn.QueryRowContext(ctx, `
		SELECT count() FROM model_pricing
		WHERE startsWith(model_pattern, '_')`).Scan(&rows); err != nil {
		return fmt.Errorf("counting clickhouse pricing metadata rows: %w", err)
	}
	if rows == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO pricing_meta (key, value, push_version)
		SELECT model_pattern, argMax(updated_at, push_version), max(push_version)
		FROM model_pricing
		WHERE startsWith(model_pattern, '_')
		GROUP BY model_pattern`); err != nil {
		return fmt.Errorf("copying clickhouse pricing metadata to pricing_meta: %w", err)
	}
	for _, table := range []string{"model_pricing_bands", "model_pricing"} {
		if _, err := conn.ExecContext(ctx,
			"DELETE FROM "+table+" WHERE startsWith(model_pattern, '_')",
		); err != nil {
			return fmt.Errorf("deleting clickhouse pricing metadata from %s: %w", table, err)
		}
	}
	return nil
}

// typePricingTimes converts the pricing tables' updated_at columns from
// String to Nullable(DateTime64). Mirrors before schema version 12 kept
// them as strings because pricing metadata shared model_pricing (see
// movePricingMeta). The old column is renamed aside, the column loop in
// EnsureSchemaOn or this function adds the typed one, a mutation fills it,
// and the old column is dropped. A time that does not parse, such as an
// empty one, becomes NULL. Every step can be repeated, so a run that stops
// partway finishes on the next start.
func typePricingTimes(ctx context.Context, conn *sql.DB) error {
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return err
	}
	for _, table := range []string{"model_pricing", "model_pricing_bands", "genai_pricing"} {
		columns := existing[table]
		var statements []string
		if columns["updated_at"].typ == tString {
			statements = append(statements,
				"ALTER TABLE "+table+" RENAME COLUMN updated_at TO updated_at_text")
		} else if _, ok := columns["updated_at_text"]; !ok {
			continue
		}
		statements = append(statements,
			"ALTER TABLE "+table+" ADD COLUMN IF NOT EXISTS updated_at "+tNullTime,
			"ALTER TABLE "+table+" UPDATE updated_at = "+
				"parseDateTime64BestEffortOrNull(updated_at_text, 6, 'UTC') "+
				"WHERE true SETTINGS mutations_sync = 2",
			"ALTER TABLE "+table+" DROP COLUMN updated_at_text",
		)
		for _, statement := range statements {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("typing clickhouse %s.updated_at: %w", table, err)
			}
		}
	}
	return nil
}

// repartitionCacheTables drops a partitioned table that an older version
// created without its partition key, so the loop that follows creates it
// again. Only the price record tables are partitioned, and they hold
// nothing a push cannot derive again. Clearing the digest the mirror was
// priced under makes the next push price the whole mirror.
func repartitionCacheTables(ctx context.Context, conn *sql.DB) error {
	keys, err := readPartitionKeys(ctx, conn)
	if err != nil {
		return err
	}
	dropped := false
	for _, t := range mirrorTables {
		key, ok := keys[t.name]
		if t.partitionBy == "" || !ok || key == t.partitionBy {
			continue
		}
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+t.name); err != nil {
			return fmt.Errorf("dropping clickhouse table %s to partition it: %w", t.name, err)
		}
		log.Printf("clickhouse schema: recreating %s partitioned by %s", t.name, t.partitionBy)
		dropped = true
	}
	if !dropped {
		return nil
	}
	return writeMetadata(ctx, conn, map[string]string{usagePricedDigestKey: ""})
}

// readPartitionKeys maps table name to its partition key expression in the
// current database.
func readPartitionKeys(ctx context.Context, conn *sql.DB) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT name, partition_key FROM system.tables WHERE database = currentDatabase()`)
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse partition keys: %w", err)
	}
	defer rows.Close()
	keys := map[string]string{}
	for rows.Next() {
		var name, key string
		if err := rows.Scan(&name, &key); err != nil {
			return nil, fmt.Errorf("scanning clickhouse partition key: %w", err)
		}
		keys[name] = key
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse partition keys: %w", err)
	}
	return keys, nil
}

// addSkipIndexes adds a table's missing skipping indexes and builds them for
// the parts already written. New parts get the indexes on insert. One
// background mutation builds them all, so a part has every index or none of
// them. Schema setup does not wait for it; until it finishes, reads scan the
// parts that lack the indexes, which only costs time.
func addSkipIndexes(ctx context.Context, conn *sql.DB, t tableSpec, existing map[string]struct{}) error {
	var add, build []string
	for _, i := range t.indexes {
		if _, has := existing[i.name]; !has {
			add = append(add, "ADD INDEX IF NOT EXISTS "+i.definition())
			build = append(build, "MATERIALIZE INDEX "+i.name)
		}
	}
	if len(add) == 0 {
		return nil
	}
	if err := execIndexDDL(ctx, conn, "ALTER TABLE "+t.name+" "+strings.Join(append(add, build...), ", ")); err != nil {
		return fmt.Errorf("adding clickhouse indexes to %s: %w", t.name, err)
	}
	log.Printf("clickhouse: building indexes on %s in the background; until they finish, searches can be slower and pushes that delete rows can wait", t.name)
	return nil
}

// lacksTextIndexSQL tells whether the server is older than its text indexes.
const lacksTextIndexSQL = `SELECT arrayMap(n -> toUInt32(n), arraySlice(splitByChar('.', version()), 1, 2)) < [26, 2]`

// execIndexDDL runs a statement that can declare an index, and names the
// server version that text indexes need when an older server rejects one.
func execIndexDDL(ctx context.Context, conn *sql.DB, query string) error {
	_, err := conn.ExecContext(ctx, query)
	if _, rejected := errors.AsType[*chdriver.Exception](err); !rejected || !strings.Contains(query, " TYPE text(") {
		return err
	}
	var old uint8
	if versionErr := conn.QueryRowContext(ctx, lacksTextIndexSQL).Scan(&old); versionErr != nil || old == 0 {
		return err
	}
	return fmt.Errorf("%w (content search needs ClickHouse 26.2 or later)", err)
}

// retiredSkipIndexes lists skipping indexes that an older release created
// and schema setup now removes.
var retiredSkipIndexes = []struct{ table, name string }{
	// These indexed raw base64 image data along with the searchable text.
	{"messages", "dialogue_pieces"},
	{"messages", "thinking_pieces"},
	{"tool_calls", "input_pieces"},
	{"tool_calls", "result_pieces"},
	{"tool_result_events", "content_pieces"},
	{"image_text", "text_pieces"},
	// A minmax on usage_messages.timestamp. Under final = 1 the exact-mode
	// expansion re-selected almost every granule it skipped, so the
	// Activity report's usage read ran 1.2x to 3.4x slower with it.
	{"usage_messages", "usage_time"},
}

// dropSkipIndex removes a skipping index. Callers check that the index
// exists first: ClickHouse queues a mutation for DROP INDEX IF EXISTS even
// when there is nothing to drop. IF EXISTS still covers two schema setups
// racing to drop it. Without alter_sync=0, DROP waits for preceding
// materializations and can hold up a push for the whole text index build.
func dropSkipIndex(ctx context.Context, conn *sql.DB, table, name string) error {
	if _, err := conn.ExecContext(ctx,
		"ALTER TABLE "+table+" DROP INDEX IF EXISTS "+name+" SETTINGS alter_sync=0"); err != nil {
		return fmt.Errorf("dropping clickhouse index %s.%s: %w", table, name, err)
	}
	return nil
}

// readSkipIndexes maps table name to the set of skipping index names in the
// current database.
func readSkipIndexes(ctx context.Context, conn *sql.DB) (map[string]map[string]struct{}, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT table, name FROM system.data_skipping_indices WHERE database = currentDatabase()`)
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse skipping indexes: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]struct{}{}
	for rows.Next() {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			return nil, fmt.Errorf("scanning clickhouse skipping index: %w", err)
		}
		if out[table] == nil {
			out[table] = map[string]struct{}{}
		}
		out[table][name] = struct{}{}
	}
	return out, rows.Err()
}

// readColumns returns each column's type and explicit codec by table and name.
func readColumns(ctx context.Context, conn *sql.DB) (map[string]map[string]columnSpec, error) {
	rows, err := conn.QueryContext(ctx,
		`SELECT table, name, type, compression_codec FROM system.columns WHERE database = currentDatabase()`)
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse columns: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]columnSpec{}
	for rows.Next() {
		var table string
		var c columnSpec
		if err := rows.Scan(&table, &c.name, &c.typ, &c.codec); err != nil {
			return nil, fmt.Errorf("scanning clickhouse columns: %w", err)
		}
		if out[table] == nil {
			out[table] = map[string]columnSpec{}
		}
		out[table][c.name] = c
	}
	return out, rows.Err()
}

// upgradeColumns only wraps existing types in LowCardinality or sets a
// missing codec. Other type changes could lose data. LowCardinality starts
// a background mutation. A codec change only affects new writes and merges,
// so old parts stay readable without a forced rewrite.
func upgradeColumns(
	ctx context.Context, conn *sql.DB, table string,
	current map[string]columnSpec, columns []columnSpec,
) error {
	for _, c := range columns {
		have, ok := current[c.name]
		if !ok {
			continue
		}
		var change string
		switch {
		case c.typ == "LowCardinality("+have.typ+")":
			change = c.ddl()
		case c.codec != "" && have.codec == "" && have.typ == c.typ:
			change = c.name + " " + c.codec
		default:
			continue
		}
		if _, err := conn.ExecContext(ctx,
			"ALTER TABLE "+table+" MODIFY COLUMN "+change); err != nil {
			return fmt.Errorf("upgrading clickhouse column %s.%s: %w", table, c.name, err)
		}
	}
	return nil
}

// CheckSchemaCompat verifies every mirror table and column exists. It names
// what is missing so an operator knows to run `clickhouse push` (which runs
// EnsureSchema) with a role that may create tables.
func CheckSchemaCompat(ctx context.Context, conn *sql.DB) error {
	return checkSchemaCompatOptions(ctx, conn, false)
}

func checkSchemaCompatOptions(ctx context.Context, conn *sql.DB, allowDeferredBackfills bool) error {
	existing, err := readColumns(ctx, conn)
	if err != nil {
		return err
	}
	var missing []string
	for _, t := range mirrorTables {
		cols, ok := existing[t.name]
		if !ok {
			missing = append(missing, t.name)
			continue
		}
		for _, c := range append(slices.Clip(t.columns), col(pushVersionCol, tVersion)) {
			if _, has := cols[c.name]; !has {
				missing = append(missing, t.name+"."+c.name)
			}
		}
	}
	if snapshot, err := usageSessionSnapshotSpec(); err != nil {
		return err
	} else if cols, ok := existing[snapshot.name]; ok {
		for _, c := range append(slices.Clip(snapshot.columns), col(chSnapshotPreparesUsage, "Bool"),
			col(usageRecordedCostsColumn, "Array(Nullable(Int64))")) {
			if _, has := cols[c.name]; !has {
				missing = append(missing, snapshot.name+"."+c.name)
			}
		}
	}
	for _, table := range []string{"usage_messages", "terminal_event_snapshots"} {
		if _, has := existing[table]; !has {
			missing = append(missing, table)
		}
	}
	if cols, ok := existing["usage_messages"]; ok {
		if _, has := cols[usageRecordedCostColumn]; !has {
			missing = append(missing, "usage_messages."+usageRecordedCostColumn)
		}
	}
	for _, table := range []string{"model_pricing", "model_pricing_bands", "genai_pricing"} {
		if existing[table]["updated_at"].typ == tString {
			return fmt.Errorf(
				"clickhouse %s comes from an older agentsview version; "+
					"run `agentsview replica clickhouse push` to upgrade it",
				table)
		}
	}
	if len(missing) == 0 {
		if allowDeferredBackfills {
			return nil
		}
		metadata, err := readMetadata(ctx, conn, "usage_messages_backfill", "terminal_event_snapshots_backfill")
		if err != nil {
			return err
		}
		for _, fill := range [][2]string{{"usage_messages_backfill", "usage"}, {"terminal_event_snapshots_backfill", "terminal event"}} {
			if metadata[fill[0]] != "1" {
				return fmt.Errorf("clickhouse %s backfill is incomplete; run `agentsview replica clickhouse push` with a role that can finish it", fill[1])
			}
		}
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf(
		"clickhouse mirror schema is missing %s; run `agentsview replica clickhouse push` with a role that can create tables",
		strings.Join(missing, ", "),
	)
}

// CheckDataVersionCompat rejects a mirror whose sessions were pushed by a
// newer AgentsView than this binary understands. ClickHouse has no global
// user_version, so the highest pushed data_version is the marker, as in the
// PostgreSQL store.
func CheckDataVersionCompat(ctx context.Context, conn *sql.DB) error {
	var maxVersion int
	err := conn.QueryRowContext(ctx,
		`SELECT MAX(data_version) FROM sessions`).Scan(&maxVersion)
	if err != nil {
		if isMissingTableError(err) {
			return nil
		}
		return fmt.Errorf("reading clickhouse data version: %w", err)
	}
	if current := db.CurrentDataVersion(); maxVersion > current {
		return &db.DataVersionTooNewError{DatabaseVersion: maxVersion, BinaryVersion: current}
	}
	return nil
}

// writeMetadata upserts sync_metadata rows using a strictly monotonic version
// above any existing FINAL row for those keys so clock rollbacks never let
// older versions be silently shadowed by ReplacingMergeTree FINAL.
func writeMetadata(ctx context.Context, conn *sql.DB, values map[string]string) error {
	_, err := writeMetadataMonotonic(ctx, conn, values, 0)
	return err
}

func writeMetadataMonotonic(
	ctx context.Context, conn *sql.DB, values map[string]string, minVersion uint64,
) (uint64, error) {
	if len(values) == 0 {
		return minVersion, nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	placeholders, args := inArgs(keys)
	var maxExisting uint64
	if err := conn.QueryRowContext(ctx,
		"SELECT max(push_version) FROM sync_metadata FINAL WHERE key IN ("+placeholders+")",
		args...,
	).Scan(&maxExisting); err != nil {
		return 0, fmt.Errorf("reading clickhouse metadata version: %w", err)
	}
	ver := max(newPushVersion(), minVersion, maxExisting+1)
	if err := writeMetadataVersion(ctx, conn, values, ver); err != nil {
		return 0, err
	}
	return ver, nil
}

func writeMetadataVersion(
	ctx context.Context, conn *sql.DB, values map[string]string, version uint64,
) error {
	if len(values) == 0 {
		return nil
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting clickhouse metadata batch: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version)")
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("preparing clickhouse metadata batch: %w", err)
	}
	defer stmt.Close()
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, err := stmt.ExecContext(ctx, k, values[k], version); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("writing clickhouse metadata %s: %w", k, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing clickhouse metadata: %w", err)
	}
	return nil
}

// readMetadataKey returns the current FINAL value and push_version for a single
// sync_metadata key. found is false when the key has no row.
func readMetadataKey(ctx context.Context, conn *sql.DB, key string) (string, uint64, bool, error) {
	var value string
	var version uint64
	err := conn.QueryRowContext(ctx,
		"SELECT value, push_version FROM sync_metadata FINAL WHERE key = ?",
		key,
	).Scan(&value, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("reading clickhouse metadata %s: %w", key, err)
	}
	return value, version, true, nil
}

// replaceMetadataIfMatch updates key to newValue only while sync_metadata FINAL
// still holds (wantValue, wantVersion), using a strictly higher push_version so
// clock rollbacks still supersede wantVersion while never overwriting a newer
// concurrent write.
func replaceMetadataIfMatch(
	ctx context.Context, conn *sql.DB, key, wantValue string, wantVersion uint64, newValue string,
) (bool, uint64, error) {
	ver := max(newPushVersion(), wantVersion+1)
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO sync_metadata (key, value, push_version) "+
			"SELECT key, ?, ? FROM sync_metadata FINAL "+
			"WHERE key = ? AND value = ? AND push_version = ?",
		newValue, ver, key, wantValue, wantVersion,
	); err != nil {
		return false, 0, fmt.Errorf("updating clickhouse metadata %s: %w", key, err)
	}
	curVal, curVer, found, err := readMetadataKey(ctx, conn, key)
	if err != nil {
		return false, 0, err
	}
	return found && curVer == ver && curVal == newValue, ver, nil
}

type metadataMatchGuard struct {
	key     string
	value   string
	version uint64
	found   bool
}

// writeMetadataGuarded atomically inserts every key/value pair in values at a
// single monotonic push_version if and only if every guard still matches
// sync_metadata FINAL. It returns the version used and whether the write
// landed as the winning version.
func writeMetadataGuarded(
	ctx context.Context, conn *sql.DB, values map[string]string, minVersion uint64, guards ...metadataMatchGuard,
) (uint64, bool, error) {
	if len(values) == 0 {
		return minVersion, true, nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	checkKeySet := make(map[string]struct{}, len(keys)+len(guards))
	checkKeys := make([]string, 0, len(keys)+len(guards))
	for _, k := range keys {
		checkKeySet[k] = struct{}{}
		checkKeys = append(checkKeys, k)
	}
	for _, g := range guards {
		if g.key == "" {
			continue
		}
		if _, exists := checkKeySet[g.key]; !exists {
			checkKeySet[g.key] = struct{}{}
			checkKeys = append(checkKeys, g.key)
		}
	}
	placeholders, phArgs := inArgs(checkKeys)
	var maxExisting uint64
	if err := conn.QueryRowContext(ctx,
		"SELECT max(push_version) FROM sync_metadata FINAL WHERE key IN ("+placeholders+")",
		phArgs...,
	).Scan(&maxExisting); err != nil {
		return 0, false, fmt.Errorf("reading clickhouse metadata version: %w", err)
	}
	ver := max(newPushVersion(), minVersion, maxExisting+1)
	for _, g := range guards {
		ver = max(ver, g.version+1)
	}

	selectParts := make([]string, len(keys))
	args := make([]any, 0, len(keys)*2+len(guards)*3+1)
	args = append(args, ver)
	for i, k := range keys {
		selectParts[i] = "SELECT ? AS key, ? AS value"
		args = append(args, k, values[k])
	}
	guardClauses := make([]string, 0, len(guards))
	for _, g := range guards {
		if g.key == "" {
			continue
		}
		if g.found {
			guardClauses = append(guardClauses, "(SELECT count() FROM sync_metadata FINAL WHERE key = ? AND value = ? AND push_version = ?) > 0")
			args = append(args, g.key, g.value, g.version)
		} else {
			guardClauses = append(guardClauses, "(SELECT count() FROM sync_metadata FINAL WHERE key = ?) = 0")
			args = append(args, g.key)
		}
	}
	query := "INSERT INTO sync_metadata (key, value, push_version) " +
		"SELECT key, value, ? FROM (" + strings.Join(selectParts, " UNION ALL ") + ")"
	if len(guardClauses) > 0 {
		query += " WHERE " + strings.Join(guardClauses, " AND ")
	}
	if _, err := conn.ExecContext(ctx, query, args...); err != nil {
		return 0, false, fmt.Errorf("writing guarded clickhouse metadata: %w", err)
	}
	verifyKey := keys[0]
	for _, g := range guards {
		if _, ok := values[g.key]; ok {
			verifyKey = g.key
			break
		}
	}
	curVal, curVer, curFound, err := readMetadataKey(ctx, conn, verifyKey)
	if err != nil {
		return 0, false, err
	}
	return ver, curFound && curVer == ver && curVal == values[verifyKey], nil
}

// readMetadataWithVersions returns the current FINAL values and push_versions
// stored for the given keys; missing keys are absent from both maps.
func readMetadataWithVersions(ctx context.Context, conn *sql.DB, keys ...string) (map[string]string, map[string]uint64, error) {
	if len(keys) == 0 {
		return map[string]string{}, map[string]uint64{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	rows, err := conn.QueryContext(ctx,
		"SELECT key, value, push_version FROM sync_metadata FINAL WHERE key IN ("+placeholders+")", args...)
	if err != nil {
		return nil, nil, fmt.Errorf("reading clickhouse metadata: %w", err)
	}
	defer rows.Close()
	values := make(map[string]string, len(keys))
	versions := make(map[string]uint64, len(keys))
	for rows.Next() {
		var k, v string
		var ver uint64
		if err := rows.Scan(&k, &v, &ver); err != nil {
			return nil, nil, fmt.Errorf("scanning clickhouse metadata: %w", err)
		}
		values[k] = v
		versions[k] = ver
	}
	return values, versions, rows.Err()
}

// readMetadata returns the values stored for the given keys; missing keys
// are absent from the map.
func readMetadata(ctx context.Context, conn *sql.DB, keys ...string) (map[string]string, error) {
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	rows, err := conn.QueryContext(ctx,
		"SELECT key, value FROM sync_metadata FINAL WHERE key IN ("+placeholders+")", args...)
	if err != nil {
		return nil, fmt.Errorf("reading clickhouse metadata: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string, len(keys))
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scanning clickhouse metadata: %w", err)
		}
		out[k] = v
	}
	return out, rows.Err()
}
