package remotesync

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/openclaw"
)

// A filtered snapshot can differ in size from its source.
// Mark this export format in application_id and store the original page count
// in user_version. The mirror can then compare logical sizes without rebuilding
// every database for each manifest or trusting a pre-filter mirror copy.
const sessionSnapshotID = 0x41565301

func matchesSessionSnapshot(path string, fileSize, sourceSize int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var header [72]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || binary.BigEndian.Uint32(header[68:]) != sessionSnapshotID {
		return false
	}
	pageSize := int64(binary.BigEndian.Uint16(header[16:]))
	if pageSize == 1 {
		pageSize = 65536
	}
	return int64(binary.BigEndian.Uint32(header[28:]))*pageSize == fileSize &&
		int64(binary.BigEndian.Uint32(header[60:]))*pageSize == sourceSize
}

func isSessionDatabase(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".db", ".sqlite", ".sqlite3":
		return true
	}
	return false
}

// Only compile-time identifiers and predicates enter the export SQL. Select
// the intersection with the installed schema so optional fields stay optional.
// Keep the lookup columns indexed for parsers that read one session at a time.
type sessionTable struct {
	name, columns, index, where string
}

func sessionTables(path string) []sessionTable {
	const usage = " input_tokens output_tokens cache_read_tokens cache_write_tokens reasoning_tokens"
	const costs = usage + " estimated_cost_usd actual_cost_usd cost_status cost_source"
	const session = "id project_id parent_id title directory time_created time_updated"
	const message = "id session_id data time_created time_updated"
	name := filepath.Base(path)
	switch name {
	case "data.sqlite3":
		return []sessionTable{{"conversations_v2", "key conversation_id value created_at updated_at", "conversation_id", ""}}
	case "state.db":
		return []sessionTable{
			{"sessions", "id source model parent_session_id started_at ended_at message_count title api_call_count transcript_revision" + costs, "id", ""},
			{"messages", "id session_id role content tool_call_id tool_calls timestamp finish_reason reasoning reasoning_content " +
				"reasoning_details codex_reasoning_items codex_message_items active compacted display_order display_metadata " +
				"display_kind _compressed_summary message_uid absorbed_message_uids", "session_id", ""},
			{"session_model_usage", "session_id model task billing_provider billing_base_url billing_mode" + costs, "session_id", ""},
			{"schema_version", "version", "", ""},
		}
	case "threads.db":
		return []sessionTable{{"threads", "id summary updated_at data_type data parent_id folder_paths created_at", "id", ""}}
	case parser.AntigravitySummariesDBName:
		return []sessionTable{{"conversation_summaries", "conversation_id title workspace_uris parent_conversation_id", "conversation_id", ""}}
	case "session-store.db":
		return []sessionTable{
			{"sessions", "id", "id", ""},
			{"assistant_usage_events", "session_id id model created_at agent_id total_nano_aiu" + usage, "session_id", ""},
		}
	case openclaw.OpenClawSQLiteDBName:
		return []sessionTable{
			{"transcript_events", "session_id seq event_json event_zstd navigation_json created_at", "session_id", ""},
			{"session_windows", "session_id session_key", "session_id", ""},
			{"session_nodes", "session_key label display_name", "session_key", ""},
		}
	case "shelley.db":
		return []sessionTable{
			{"conversations", "conversation_id slug user_initiated created_at updated_at cwd parent_conversation_id model", "conversation_id", ""},
			{"messages", "conversation_id sequence_id type llm_data user_data usage_data created_at", "conversation_id", ""},
		}
	case "codebuddy.db":
		return []sessionTable{{"conversations", "id runtime_session_id workspace_authority deleted_at title custom_title fork_source_id", "runtime_session_id", ""}}
	case "session.sqlite":
		return []sessionTable{
			{"ItemTable", "key value", "key", " WHERE key IN ('agentHost:sessionManifest','agentHost:turnModel')"},
			{"cursorDiskKV", "key value", "key", " WHERE key GLOB 'agentKv:blob:*' AND length(key)=77 AND substr(key,14) NOT GLOB '*[^0-9a-f]*'"},
		}
	}
	for _, format := range []parser.OpenCodeFormat{parser.OpenCodeFmt, parser.KiloFmt, parser.MimoFmt, parser.IcodemateFmt} {
		if format.MatchesDBName(name) {
			return []sessionTable{
				{"project", "id worktree", "id", ""},
				{"session", session, "id", ""},
				{"message", message, "session_id", ""},
				{"part", message + " message_id", "session_id", ""},
				{"session_v2", session + " time_idle", "id", ""},
				{"session_message", message + " type seq", "session_id", ""},
				{"session_part", "session_id message_id ordinal data time_updated", "session_id", ""},
				{"kv", "key value", "key", " WHERE key = 'migration.v1-v2'"},
			}
		}
	}
	if filepath.Base(filepath.Dir(path)) == "conversations" && filepath.Ext(path) == ".db" {
		return []sessionTable{
			{"steps", "idx step_type step_payload", "idx", ""},
			{"gen_metadata", "idx data", "idx", ""},
			{"executor_metadata", "idx data", "idx", ""},
		}
	}
	return nil
}

// Build a new database from the pinned backup. Dropping tables in a copy
// would leave their content in free pages, indexes and journal files. Never
// copy schema SQL, views, triggers or virtual tables from the producer.
func exportSessionTables(ctx context.Context, dir, source string) (err error) {
	tables := sessionTables(source)
	if len(tables) == 0 {
		return fmt.Errorf("no session export for %q", source)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "state.db"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS src", sqliteReadOnlyDSN(filepath.Join(dir, "source.db"))); err != nil {
		return err
	}
	var pageSize, pages int64
	if err := conn.QueryRowContext(ctx, "PRAGMA src.page_size").Scan(&pageSize); err != nil {
		return err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA src.page_count").Scan(&pages); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(
		"PRAGMA main.page_size=%d; PRAGMA main.application_id=%d; PRAGMA main.user_version=%d",
		pageSize, sessionSnapshotID, int32(pages))); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range tables {
		if err := table.copy(ctx, tx); err != nil {
			return fmt.Errorf("export %s: %w", table.name, err)
		}
		if table.name == "steps" {
			if err := antigravity.WriteSnapshotSchema(ctx, tx); err != nil {
				return fmt.Errorf("record Antigravity source schema: %w", err)
			}
		}
	}
	return tx.Commit()
}

func (t sessionTable) copy(ctx context.Context, tx *sql.Tx) error {
	var columns string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(group_concat(name), '')
		FROM pragma_table_info(?, 'src')
		WHERE EXISTS (SELECT 1 FROM pragma_table_list WHERE schema='src' AND type='table' AND name=?)`,
		t.name, t.name).Scan(&columns)
	if err != nil || columns == "" {
		return err
	}
	present := strings.Split(columns, ",")
	keep := slices.DeleteFunc(strings.Fields(t.columns), func(column string) bool {
		return !slices.Contains(present, column)
	})
	if len(keep) == 0 {
		return nil
	}
	query := "CREATE TABLE main." + t.name + " AS SELECT " + strings.Join(keep, ",") + " FROM src." + t.name + t.where
	if _, err := tx.ExecContext(ctx, query); err != nil {
		return err
	}
	if slices.Contains(keep, t.index) {
		_, err = tx.ExecContext(ctx, "CREATE INDEX main.idx_"+t.name+" ON "+t.name+"("+t.index+")")
	}
	return err
}
