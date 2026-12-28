package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

type sqlContextExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// ExecWithoutCancel runs cleanup SQL even if the operation context was canceled.
func ExecWithoutCancel(
	ctx context.Context,
	execer sqlContextExecer,
	query string,
	args ...any,
) (sql.Result, error) {
	return execer.ExecContext(context.WithoutCancel(ctx), query, args...)
}

// Before this version, every Codex rollout of a thread shared one session ID.
const CodexRevertPageDataVersion = 131

// Before this version, a revert page whose header named its own rollout was
// stored as codex:<rollout> instead of codex:<thread>_<rollout>.
const CodexLegacyPageHeaderDataVersion = 134

// codexThreadIdentityDataVersion preserves the first session_meta identity.
const codexThreadIdentityDataVersion = 137

// OldDBHasTable checks if a table exists in old_db.
// Must be called within a connection that has old_db attached.
func OldDBHasTable(
	ctx context.Context, tx *sql.Tx, name string,
) bool {
	var n int
	err := tx.QueryRowContext(ctx,
		"SELECT 1 FROM old_db.sqlite_master WHERE type='table' AND name=?",
		name,
	).Scan(&n)
	return err == nil && n == 1
}

const SanitizedSourceDataVersion = 58

// OldDBHasColumn checks if a column exists in an old_db table
// via PRAGMA table_info. Safe to call even if the table is missing.
func OldDBHasColumn(ctx context.Context, tx *sql.Tx, table, column string) bool {
	var exists bool
	err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM pragma_table_info(?, 'old_db') WHERE name = ?)",
		table, column,
	).Scan(&exists)
	return err == nil && exists
}

const DropCodexSessionIDMapSQL = `DROP VIEW IF EXISTS _codex_page_metadata; DROP TABLE IF EXISTS _codex_session_ids`

// PrepareCodexSessionIDMap resolves old rollout filenames once per copy.
// The complete map also handles pre-version-40 fork identities. Pre-131
// thread-to-page mappings and pre-134 rollout-to-page mappings move curation,
// Recall, and conversation identities. Only the pre-134 mappings retire the
// source ID. Proven pre-137 thread corrections also move transcript metadata.
// Only retired mappings remap relationships, labels, and launcher
// parents (retired = 1). A pre-134 candidate whose source ID the fresh parse
// already produced is no page: the parser rejected it and kept its own ID.
// Populate in batches, then check destination IDs with joins instead of one
// query per candidate. The view includes pages as they are copied or parsed.
func PrepareCodexSessionIDMap(ctx context.Context, conn *sql.Conn, includeLegacyForks bool) (version int, err error) {
	defer func() {
		if err != nil {
			_, _ = ExecWithoutCancel(ctx, conn, DropCodexSessionIDMapSQL)
		}
	}()
	if _, err := conn.ExecContext(ctx, `
		CREATE TEMP TABLE _codex_session_ids (
			source_id TEXT PRIMARY KEY, target_id TEXT NOT NULL, is_page INTEGER NOT NULL,
			retired INTEGER NOT NULL DEFAULT 0
		);
		CREATE TEMP VIEW _codex_page_metadata AS
		SELECT source_id, target_id FROM _codex_session_ids
		WHERE is_page = 1 AND target_id IN (SELECT id FROM main.sessions)`); err != nil {
		return 0, fmt.Errorf("creating Codex session map: %w", err)
	}
	var hasSessionFiles bool
	if err := conn.QueryRowContext(ctx, "PRAGMA old_db.user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("reading Codex source version: %w", err)
	}
	version, _ = DecodeUserVersion(version)
	if version >= codexThreadIdentityDataVersion && !includeLegacyForks {
		return version, nil
	}
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('sessions', 'old_db') WHERE name = 'file_path'
	)`).Scan(&hasSessionFiles); err != nil {
		return 0, fmt.Errorf("probing Codex session files: %w", err)
	}
	if !hasSessionFiles {
		return version, nil
	}
	candidates := make(map[string]string)
	if version < CodexLegacyPageHeaderDataVersion || includeLegacyForks {
		candidates, err = codexRowsReparsedElsewhere(ctx, conn)
		if err != nil {
			return 0, err
		}
	}
	// Thread corrections require the fresh parse at the exact stored path.
	// Filename mappings remain available only for the older page/fork repair.
	threads := make(map[string]string)
	if version < codexThreadIdentityDataVersion {
		threads, err = codexThreadCorrections(ctx, conn)
		if err != nil {
			return 0, err
		}
	}
	targets := make(map[string]bool, len(threads))
	for _, target := range threads {
		targets[target] = true
	}
	for source, target := range threads {
		if isCodexThreadCorrection(threads, targets, source, target) {
			candidates[source] = target
		}
	}
	var args []any
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO _codex_session_ids (source_id,target_id,is_page,retired) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(args)/4), ","), args...)
		args = args[:0]
		return err
	}
	for sourceID, targetID := range candidates {
		prefixEnd := strings.LastIndex(sourceID, ":") + 1
		sourceKey := sourceID[prefixEnd:]
		targetKey := targetID[strings.LastIndex(targetID, ":")+1:]
		thread := parser.CodexThreadIDFromSessionKey(targetKey)
		headPage := version < CodexRevertPageDataVersion && thread == sourceKey
		retired := !headPage && version < CodexLegacyPageHeaderDataVersion &&
			thread != targetKey && targetKey == thread+"_"+sourceKey
		misfiledThread := isCodexThreadCorrection(threads, targets, sourceID, targetID)
		args = append(args, sourceID, targetID, headPage || retired || misfiledThread, retired)
		if len(args) >= 900 {
			if err := flush(); err != nil {
				return 0, fmt.Errorf("mapping Codex session IDs: %w", err)
			}
		}
	}
	if err := flush(); err != nil {
		return 0, fmt.Errorf("mapping Codex session IDs: %w", err)
	}
	// The parse is the authority. When it already holds the old ID, it kept
	// that file under its own ID (a header whose session_id disagrees with
	// the file name is not a page), so migrating would duplicate it.
	if _, err := conn.ExecContext(ctx, `
		UPDATE _codex_session_ids SET is_page = 0, retired = 0
		WHERE retired = 1 AND source_id IN (SELECT id FROM main.sessions)`); err != nil {
		return 0, fmt.Errorf("dropping Codex pages the parser kept: %w", err)
	}
	return version, nil
}

// CodexFormatAgentsSQL is the quoted SQL IN list of agents whose sessions are
// Codex rollout pages, and CodexFormatIDGlobSQL matches their session IDs with
// or without a host prefix. Agent names are fixed identifiers, so inlining
// them is safe.
var CodexFormatAgentsSQL, CodexFormatIDGlobSQL = func() (string, string) {
	var in, globs []string
	for _, agent := range parser.CodexFormatAgents() {
		in = append(in, "'"+string(agent)+"'")
		globs = append(globs,
			"id GLOB '"+string(agent)+":*'", "id GLOB '*~"+string(agent)+":*'")
	}
	return strings.Join(in, ", "), strings.Join(globs, " OR ")
}()

func codexThreadCorrections(ctx context.Context, conn *sql.Conn) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT old.id, fresh.id
		FROM old_db.sessions old JOIN main.sessions fresh ON fresh.file_path = old.file_path
		WHERE old.agent IN (`+CodexFormatAgentsSQL+`) AND fresh.agent = old.agent
		  AND old.id != fresh.id AND fresh.deleted_at IS NULL AND old.deleted_at IS NULL
		  AND old.id NOT IN (SELECT id FROM main.excluded_sessions)`)
	if err != nil {
		return nil, fmt.Errorf("finding reparsed Codex threads: %w", err)
	}
	defer rows.Close()
	threads := make(map[string]string)
	for rows.Next() {
		var source, target string
		if err := rows.Scan(&source, &target); err != nil {
			return nil, fmt.Errorf("scanning reparsed Codex threads: %w", err)
		}
		threads[source] = target
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading reparsed Codex threads: %w", err)
	}
	return threads, nil
}

// isCodexThreadCorrection excludes both ends of a correction chain.
func isCodexThreadCorrection(threads map[string]string, targets map[string]bool, source, target string) bool {
	return threads[source] == target && threads[target] == "" && !targets[source]
}

// codexRowsReparsedElsewhere maps each old Codex-format row to the id its
// rollout file's name gives, when that id differs.
func codexRowsReparsedElsewhere(ctx context.Context, conn *sql.Conn) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT id, file_path FROM old_db.sessions
		WHERE agent IN (`+CodexFormatAgentsSQL+`)
		  AND file_path IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("finding stale codex rows: %w", err)
	}
	defer rows.Close()
	liveIDs := make(map[string]string)
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, fmt.Errorf("scanning stale codex row: %w", err)
		}
		key := parser.CodexSessionUUIDFromPath(path)
		prefixEnd := strings.LastIndex(id, ":") + 1
		if key != "" && prefixEnd > 0 && id[prefixEnd:] != key {
			liveIDs[id] = id[:prefixEnd] + key
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading stale codex rows: %w", err)
	}
	return liveIDs, nil
}
