package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func replacePGSessionAliases(
	ctx context.Context, tx pgSessionExecer, sess db.Session,
) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM session_aliases WHERE session_id = $1`,
		sess.ID,
	); err != nil {
		return fmt.Errorf("deleting pg session aliases for %s: %w", sess.ID, err)
	}
	for _, aliasID := range pgSessionAliasIDs(sess) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_aliases (session_id, alias_id)
			 VALUES ($1, $2)
			 ON CONFLICT (session_id, alias_id) DO NOTHING`,
			sess.ID, aliasID,
		); err != nil {
			return fmt.Errorf(
				"storing pg session alias %s for %s: %w",
				aliasID, sess.ID, err,
			)
		}
	}
	return nil
}

func pgSessionAliasIDs(sess db.Session) []string {
	if sess.FilePath == nil {
		return nil
	}
	aliasID := pgVibeFallbackAliasID(sess.ID, sess.Agent, *sess.FilePath)
	if aliasID == "" {
		return nil
	}
	return []string{aliasID}
}

func pgSessionTombstoneIDs(sess db.Session) []string {
	ids := append([]string{sess.ID}, pgSessionAliasIDs(sess)...)
	ids = append(ids, pgRetiredCodexRolloutIDs(sess)...)
	return uniqueNonEmptyStrings(ids)
}

// pgRetiredCodexRolloutIDs returns the bare rollout id a canonical Codex page
// held before data version 134. A permanent purge of that old row leaves only
// its exclusion, so the canonical page must honor an exclusion recorded there.
func pgRetiredCodexRolloutIDs(sess db.Session) []string {
	if !parser.IsCodexFormatAgent(parser.AgentType(sess.Agent)) {
		return nil
	}
	prefixEnd := strings.LastIndex(sess.ID, ":") + 1
	key := sess.ID[prefixEnd:]
	thread := parser.CodexThreadIDFromSessionKey(key)
	if thread == key {
		return nil
	}
	return []string{sess.ID[:prefixEnd] + key[len(thread)+1:]}
}

func pgVibeFallbackAliasID(id, agent, filePath string) string {
	if agent != "vibe" || filePath == "" {
		return ""
	}
	dir := filepath.Base(filepath.Dir(filePath))
	if !strings.HasPrefix(dir, "session_") {
		return ""
	}
	fallbackID := "vibe:" + dir
	if idx := strings.LastIndex(id, "vibe:"); idx > 0 {
		fallbackID = id[:idx] + fallbackID
	}
	if fallbackID == id {
		return ""
	}
	return fallbackID
}

func insertPGExcludedSessionIDs(
	ctx context.Context, execer pgSessionExecer, ids []string,
) error {
	ids = uniqueNonEmptyStrings(ids)
	if len(ids) == 0 {
		return nil
	}
	if _, err := execer.ExecContext(ctx,
		`INSERT INTO excluded_sessions (id)
		 SELECT requested.id FROM unnest($1::text[]) requested(id) WHERE NOT EXISTS(SELECT 1 FROM sessions s WHERE s.id=requested.id AND s.rollout_hidden)
		 ON CONFLICT (id) DO NOTHING`,
		ids,
	); err != nil {
		return fmt.Errorf("recording pg excluded session ids: %w", err)
	}
	return nil
}

func uniqueNonEmptyStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// Record thread scope before exact aliases, so a later per-file tombstone
// cannot narrow an existing permanent whole-thread exclusion.
func insertPGTrashedSessionExclusions(ctx context.Context, tx *sql.Tx, ids, scopedIDs []string) error {
	if len(scopedIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO excluded_sessions (id, include_codex_pages, owner_marker, machine, agent)
			SELECT id, TRUE, owner_marker, machine, agent FROM sessions WHERE id = ANY($1) AND NOT rollout_hidden
			ON CONFLICT (id) DO UPDATE SET
				owner_marker = CASE WHEN excluded_sessions.include_codex_pages
					THEN excluded_sessions.owner_marker ELSE EXCLUDED.owner_marker END,
				machine = CASE WHEN excluded_sessions.include_codex_pages
					THEN excluded_sessions.machine ELSE EXCLUDED.machine END,
				agent = CASE WHEN excluded_sessions.include_codex_pages
					THEN excluded_sessions.agent ELSE EXCLUDED.agent END,
				include_codex_pages = TRUE`, scopedIDs); err != nil {
			return fmt.Errorf("recording excluded Codex threads: %w", err)
		}
	}
	return insertPGExcludedSessionIDs(ctx, tx, ids)
}

func checkPGProtectedSessionExclusions(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	candidates := make(map[string]bool, len(ids))
	for _, id := range ids {
		candidates[id] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT s.id,s.agent,s.file_path,a.alias_id
  FROM sessions s LEFT JOIN session_aliases a ON a.session_id=s.id
  WHERE s.rollout_hidden`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sess db.Session
		var source, alias sql.NullString
		if err := rows.Scan(&sess.ID, &sess.Agent, &source, &alias); err != nil {
			return err
		}
		if source.Valid {
			sess.FilePath = &source.String
		}
		protected := pgSessionTombstoneIDs(sess)
		if alias.Valid {
			protected = append(protected, alias.String)
		}
		for _, id := range protected {
			if candidates[id] {
				return db.ErrProtectedSessionPurge
			}
		}
	}
	return rows.Err()
}
