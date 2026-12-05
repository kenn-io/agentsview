package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/config"
)

// These are the grants used by Project, SettlePendingSignals, generation
// selection/rollout and supported raw/legacy curation. Friction rows are replaced
// when their rule version is stale; other child payload deletes follow the
// sessions foreign key. Row locks on raw_session_groups require UPDATE even
// though its immutable group identity is never rewritten.
var hostedProjectionPrivileges = []struct{ table, privileges string }{
	{"raw_rollout_scopes", "SELECT"},
	{"sessions", "SELECT,INSERT,UPDATE,DELETE"},
	{"messages", "SELECT,INSERT"},
	{"tool_calls", "SELECT,INSERT"},
	{"tool_result_events", "SELECT,INSERT"},
	{"usage_events", "SELECT,INSERT"},
	{"session_plan_usage", "SELECT,INSERT"},
	{"session_usage_totals", "SELECT,INSERT"},
	{"secret_findings", "SELECT,INSERT"},
	{"friction_findings", "SELECT,INSERT,DELETE"},
	{"excluded_sessions", "SELECT,INSERT,UPDATE"},
	{"session_aliases", "SELECT"},
	{"starred_sessions", "SELECT,INSERT,DELETE"},
	{"pinned_messages", "SELECT,INSERT,UPDATE,DELETE"},
	{"raw_source_projections", "SELECT,INSERT,UPDATE"},
	{"raw_projection_generations", "SELECT,INSERT"},
	{"raw_session_groups", "SELECT,INSERT,UPDATE"},
	{"raw_content_revisions", "SELECT,INSERT,UPDATE"},
	{"raw_message_dialogue", "SELECT,INSERT,UPDATE,DELETE"},
	{"raw_session_branches", "SELECT,INSERT,UPDATE"},
	{"session_sources", "SELECT,INSERT,UPDATE,DELETE"},
	{"raw_source_contributions", "SELECT,INSERT"},
	{"raw_session_public_aliases", "SELECT,INSERT"},
	{"raw_curation", "SELECT,INSERT,UPDATE,DELETE"},
	{"raw_pins", "SELECT,INSERT,UPDATE,DELETE"},
	{"raw_corpus_state", "SELECT,INSERT,UPDATE"},
	{"raw_embedding_outbox", "SELECT,INSERT"},
	{"raw_session_links", "SELECT,INSERT,DELETE"},
	{"raw_projection_rollouts", "SELECT,INSERT,UPDATE"},
	{"sync_metadata", "SELECT,INSERT,UPDATE"},
}

// Hosted reads resolve saved prices regardless of whether raw derivation is
// enabled. Keep these read grants separate from projection writes so a serving
// role without pricing refresh mutation privileges can still start.
var hostedPricingReadPrivileges = []struct{ table, privileges string }{
	{"model_pricing", "SELECT"},
	{"model_pricing_bands", "SELECT"},
	{"genai_pricing", "SELECT"},
}

// CheckHostedRuntimeWritable is a read-only preflight, never provisioning.
// The configured content policy determines whether the shared usage-only writer
// also needs to remove previously stored vector content.
func CheckHostedRuntimeWritable(ctx context.Context, database *sql.DB, schema string, archive config.ArchiveContent) error {
	writable, err := CanWriteRawSyncSchema(ctx, database, schema)
	if err != nil {
		return err
	}
	if !writable {
		return errors.New("hosted runtime requires writable tenant storage")
	}
	var readOnly string
	if err = database.QueryRowContext(ctx, `SHOW transaction_read_only`).Scan(&readOnly); err != nil {
		return err
	}
	if readOnly != "off" {
		return errors.New("hosted runtime requires writable tenant storage")
	}
	for _, grant := range hostedProjectionPrivileges {
		if err = checkHostedTablePrivileges(ctx, database, schema, grant.table, grant.privileges); err != nil {
			return err
		}
	}
	for _, grant := range hostedPricingReadPrivileges {
		if err = checkHostedTablePrivileges(ctx, database, schema, grant.table, grant.privileges); err != nil {
			return err
		}
	}
	// Missing columns count as missing grants: a runtime started before owner
	// provisioning adds them gets the provisioning message, not a SQL error.
	var observationsWritable bool
	err = database.QueryRowContext(ctx, `SELECT count(*) = 3 AND COALESCE(bool_and(has_column_privilege(a.attrelid, a.attnum, 'UPDATE')), false) FROM pg_attribute a WHERE a.attrelid = to_regclass(format('%I.tool_calls', $1::text)) AND a.attname IN ('observed_outcome', 'observed_repeat', 'sequence_ending') AND NOT a.attisdropped`, schema).Scan(&observationsWritable)
	if err != nil {
		return fmt.Errorf("checking tool_calls observation privileges: %w", err)
	}
	if !observationsWritable {
		return errors.New("hosted runtime cannot update tool_calls observed_outcome, observed_repeat, and sequence_ending; owner provisioning required")
	}
	var dialogueWritable bool
	err = database.QueryRowContext(ctx, `SELECT COALESCE(bool_and(has_column_privilege(a.attrelid, a.attnum, 'UPDATE')), false) FROM pg_attribute a WHERE a.attrelid = to_regclass(format('%I.messages', $1::text)) AND a.attname = 'dialogue_text' AND NOT a.attisdropped`, schema).Scan(&dialogueWritable)
	if err != nil {
		return fmt.Errorf("checking message dialogue privileges: %w", err)
	}
	if !dialogueWritable {
		return errors.New("hosted runtime cannot update messages.dialogue_text; owner provisioning required")
	}
	// nextval accepts USAGE or UPDATE. GENERATED AS IDENTITY does not require
	// sequence privileges; neither does a provisioned sequence-free ID default.
	for _, table := range []string{"tool_calls", "tool_result_events", "usage_events", "pinned_messages"} {
		var allowed bool
		err = database.QueryRowContext(ctx, `SELECT a.attidentity<>'' OR pg_get_serial_sequence(format('%I.%I',$1::text,$2::text),'id') IS NULL OR has_sequence_privilege(pg_get_serial_sequence(format('%I.%I',$1::text,$2::text),'id'),'USAGE,UPDATE') FROM pg_attribute a WHERE a.attrelid=to_regclass(format('%I.%I',$1::text,$2::text)) AND a.attname='id' AND NOT a.attisdropped`, schema, table).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("hosted runtime sequence privileges for %s are incomplete; owner provisioning required", table)
		}
	}
	if archive.UsageOnly() {
		return checkHostedUsageVectorPrivileges(ctx, database, schema, "")
	}
	return nil
}

// CheckHostedPricingRefreshPrivileges checks the grants used by the optional
// hosted pricing refresh worker. A runtime that only serves saved hosted rows
// does not need these mutation grants.
func CheckHostedPricingRefreshPrivileges(ctx context.Context, database *sql.DB, schema string) error {
	for _, grant := range []struct{ table, privileges string }{
		{"model_pricing", "SELECT,INSERT,UPDATE,DELETE"},
		// Refresh replaces all bands for a model, so it only inserts and
		// deletes child rows; it never updates one in place.
		{"model_pricing_bands", "SELECT,INSERT,DELETE"},
		// GenAI refresh upserts the singleton document and never deletes it.
		{"genai_pricing", "SELECT,INSERT,UPDATE"},
	} {
		if err := checkHostedTablePrivileges(ctx, database, schema, grant.table, grant.privileges); err != nil {
			return fmt.Errorf("hosted pricing refresh privileges for %s are incomplete; owner provisioning required: %w", grant.table, err)
		}
	}
	return nil
}

func checkHostedTablePrivileges(ctx context.Context, database *sql.DB, schema, table, privileges string) error {
	var allowed bool
	err := database.QueryRowContext(ctx, `SELECT bool_and(has_table_privilege(format('%I.%I',$1::text,$2::text),p)) FROM unnest(string_to_array($3::text,',')) p`, schema, table, privileges).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("hosted runtime projection privileges for %s are incomplete; owner provisioning required", table)
	}
	return nil
}

func checkHostedUsageVectorPrivileges(ctx context.Context, database *sql.DB, schema, fingerprint string) error {
	var active int64
	if fingerprint != "" {
		id, _, ok, err := LookupVectorGeneration(ctx, database, fingerprint)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("hosted embedding generation is missing; run hosted-provision")
		}
		exists, err := VectorChunkTableExists(ctx, database, id)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%s is missing; run hosted-provision", vectorChunkTable(id))
		}
		active = id
	}
	var exists bool
	if err := database.QueryRowContext(ctx, `SELECT to_regclass(format('%I.vector_documents',$1::text)) IS NOT NULL`, schema).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	shared := "SELECT,DELETE"
	if fingerprint != "" {
		shared = "SELECT,INSERT,UPDATE,DELETE"
	}
	for _, grant := range []struct{ table, privileges string }{{"vector_generations", "SELECT"}, {"vector_documents", shared}, {"vector_push_state", shared}} {
		if err := checkHostedTablePrivileges(ctx, database, schema, grant.table, grant.privileges); err != nil {
			return err
		}
	}
	// Match clearSessionVectorsTx's current-generation table selection exactly.
	rows, err := database.QueryContext(ctx, `SELECT 'vector_chunks_g'||id FROM vector_generations WHERE to_regclass(format('%I.%I',$1::text,'vector_chunks_g'||id)) IS NOT NULL`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table string
		if err = rows.Scan(&table); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, table)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, table := range tables {
		privileges := "SELECT,DELETE"
		if active != 0 && table == vectorChunkTable(active) {
			privileges = "SELECT,INSERT,DELETE"
		}
		if err = checkHostedTablePrivileges(ctx, database, schema, table, privileges); err != nil {
			return err
		}
	}
	return nil
}

// CheckHostedVectorPrivileges checks the grants needed by the embedding worker.
func CheckHostedVectorPrivileges(ctx context.Context, database *sql.DB, schema, fingerprint string) error {
	return checkHostedUsageVectorPrivileges(ctx, database, schema, fingerprint)
}
