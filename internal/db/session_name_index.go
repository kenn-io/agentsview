package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/kit/search/textmatch"
)

// The session title index lists, for each three-character sequence, the
// sessions whose shown name or opening message contains it, by sessions.rowid.
// It holds folded text and, like the substring index, only has to return a
// superset: search still matches each candidate.
const (
	SessionNameIndexTable    = "session_name_trigram_fts"
	SessionNameIndexStateKey = "session_name_index_ready"
	SessionNameIndexVersion  = "3"
	sessionNameIndexReady    = SessionNameIndexVersion + ":ready"
)

// display_name hides session_name, so only the shown name is indexed.
const sessionNameIndexDDL = `
CREATE VIRTUAL TABLE IF NOT EXISTS session_name_trigram_fts USING fts5(
    name, first_message,
    content='', contentless_delete=1, tokenize='trigram', detail='none'
);
CREATE TRIGGER IF NOT EXISTS session_name_trigram_fts_ai AFTER INSERT ON sessions BEGIN
    INSERT INTO session_name_trigram_fts(rowid, name, first_message)
        VALUES (new.rowid, agentsview_fold_text(agentsview_search_text(COALESCE(new.display_name, new.session_name, ''))), agentsview_fold_text(agentsview_search_text(COALESCE(new.first_message, ''))));
END;
CREATE TRIGGER IF NOT EXISTS session_name_trigram_fts_ad AFTER DELETE ON sessions BEGIN
    DELETE FROM session_name_trigram_fts WHERE rowid = old.rowid;
END;
CREATE TRIGGER IF NOT EXISTS session_name_trigram_fts_au
AFTER UPDATE OF display_name, session_name, first_message ON sessions
WHEN COALESCE(old.display_name, old.session_name) IS NOT COALESCE(new.display_name, new.session_name)
    OR old.first_message IS NOT new.first_message BEGIN
    DELETE FROM session_name_trigram_fts WHERE rowid = old.rowid;
    INSERT INTO session_name_trigram_fts(rowid, name, first_message)
        VALUES (new.rowid, agentsview_fold_text(agentsview_search_text(COALESCE(new.display_name, new.session_name, ''))), agentsview_fold_text(agentsview_search_text(COALESCE(new.first_message, ''))));
END;
`

// dropSessionNameIndexTx removes the title index and its triggers.
func dropSessionNameIndexTx(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range []string{
		"DROP TRIGGER IF EXISTS session_name_trigram_fts_ai",
		"DROP TRIGGER IF EXISTS session_name_trigram_fts_ad",
		"DROP TRIGGER IF EXISTS session_name_trigram_fts_au",
		"DROP TABLE IF EXISTS " + SessionNameIndexTable,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("dropping session title index: %w", err)
		}
	}
	return nil
}

// prepareSessionNameIndexTx creates a missing or outdated title index and reports whether
// a build is owed. The caller holds the write lock.
func prepareSessionNameIndexTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var exists, hasSessions bool
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?),
		EXISTS(SELECT 1 FROM sessions),
		(SELECT CAST(value AS TEXT) FROM stats WHERE key=?)`,
		SessionNameIndexTable, SessionNameIndexStateKey,
	).Scan(&exists, &hasSessions, &state); err != nil {
		return false, err
	}
	version, _, _ := strings.Cut(state.String, ":")
	older := state.Valid && (version == "1" || version == "2")
	if state.Valid && !older && version != SessionNameIndexVersion {
		return false, nil
	}
	if older {
		if hasSessions {
			if err := detachFTSData(ctx, tx, SessionNameIndexTable, SessionNameIndexTable); err != nil {
				return false, err
			}
		}
		if err := dropSessionNameIndexTx(ctx, tx); err != nil {
			return false, err
		}
	} else if exists && state.Valid {
		return state.String != sessionNameIndexReady, nil
	}
	value := sessionNameIndexReady
	if hasSessions {
		value = SessionNameIndexVersion + ":0"
	}
	if _, err := tx.ExecContext(ctx, sessionNameIndexDDL); err != nil {
		return false, fmt.Errorf("creating session title index: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT OR REPLACE INTO stats(key,value) VALUES(?, ?)", SessionNameIndexStateKey, value,
	); err != nil {
		return false, err
	}
	return hasSessions, nil
}

// buildSessionNameBatchTx indexes the next ToolSubstringBatchRows sessions. It
// reports false when the title index has nothing left to build. The caller
// holds the write lock.
func buildSessionNameBatchTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT CAST(value AS TEXT) FROM stats WHERE key=?)", SessionNameIndexStateKey).Scan(&state); err != nil {
		return false, err
	}
	if !strings.HasPrefix(state.String, SessionNameIndexVersion+":") || state.String == sessionNameIndexReady {
		return false, nil
	}
	var after int64
	if _, err := fmt.Sscanf(state.String, SessionNameIndexVersion+":%d", &after); err != nil {
		return false, fmt.Errorf("invalid session title cursor %q", state.String)
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT max(rowid) FROM (SELECT rowid FROM sessions WHERE rowid > ? ORDER BY rowid LIMIT ?)",
		after, ToolSubstringBatchRows,
	).Scan(&last); err != nil {
		return false, err
	}
	value := sessionNameIndexReady
	if last.Valid {
		value = fmt.Sprintf("%s:%d", SessionNameIndexVersion, last.Int64)
		// Triggers may already have listed sessions written since the build began.
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM "+SessionNameIndexTable+" WHERE rowid > ? AND rowid <= ?", after, last.Int64,
		); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO "+SessionNameIndexTable+`(rowid, name, first_message)
			SELECT rowid, agentsview_fold_text(agentsview_search_text(COALESCE(display_name, session_name, ''))),
				agentsview_fold_text(agentsview_search_text(COALESCE(first_message, '')))
			FROM sessions WHERE rowid > ? AND rowid <= ?`, after, last.Int64,
		); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=? WHERE key=?", value, SessionNameIndexStateKey); err != nil {
		return false, err
	}
	return true, nil
}

func HasSessionNameIndex(ctx context.Context, q RecallQueryRower) bool {
	return hasBuiltIndex(ctx, q, SessionNameIndexStateKey, sessionNameIndexReady, SessionNameIndexTable)
}

// SessionNameCandidates returns the title index query for literal, or "" when
// search should read every session: the index is not ready, the literal has no
// trigram, or it lists more than a substringIndexMaxShare share of sessions.
func (db *DB) SessionNameCandidates(ctx context.Context, tx *sql.Tx, literal string) (string, error) {
	query, ok := SubstringIndexQuery(textmatch.Fold(literal))
	if !ok || !HasSessionNameIndex(ctx, tx) {
		return "", nil
	}
	var sessions int64
	if err := tx.QueryRowContext(ctx, "SELECT value FROM stats WHERE key='session_count'").Scan(&sessions); err != nil {
		return "", fmt.Errorf("sizing session title search: %w", err)
	}
	selective, err := db.SubstringIndexSelective(ctx, tx, SessionNameIndexTable, query, sessions)
	if err != nil || !selective {
		return "", err
	}
	return query, nil
}
