package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// The session title index lists, for each three-character sequence, the
// sessions whose shown name or opening message contains it, by sessions.rowid.
// Like the substring index it only has to return a superset: search still
// applies its LIKE to each candidate.
const (
	sessionNameIndexTable    = "session_name_trigram_fts"
	sessionNameIndexStateKey = "session_name_index_ready"
	sessionNameIndexVersion  = "1"
	sessionNameIndexReady    = sessionNameIndexVersion + ":ready"
)

// display_name hides session_name, so only the shown name is indexed.
const sessionNameIndexDDL = `
CREATE VIRTUAL TABLE IF NOT EXISTS session_name_trigram_fts USING fts5(
    name, first_message,
    content='', contentless_delete=1, tokenize='trigram', detail='none'
);
CREATE TRIGGER IF NOT EXISTS session_name_trigram_fts_ai AFTER INSERT ON sessions BEGIN
    INSERT INTO session_name_trigram_fts(rowid, name, first_message)
        VALUES (new.rowid, COALESCE(new.display_name, new.session_name), new.first_message);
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
        VALUES (new.rowid, COALESCE(new.display_name, new.session_name), new.first_message);
END;
`

// prepareSessionNameIndexTx creates a missing title index and reports whether
// a build is owed. The caller holds the write lock.
func prepareSessionNameIndexTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var exists, hasSessions bool
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?),
		EXISTS(SELECT 1 FROM sessions),
		(SELECT CAST(value AS TEXT) FROM stats WHERE key=?)`,
		sessionNameIndexTable, sessionNameIndexStateKey,
	).Scan(&exists, &hasSessions, &state); err != nil {
		return false, err
	}
	if state.Valid && !strings.HasPrefix(state.String, sessionNameIndexVersion+":") {
		return false, nil
	}
	if exists && state.Valid {
		return state.String != sessionNameIndexReady, nil
	}
	value := sessionNameIndexReady
	if hasSessions {
		value = sessionNameIndexVersion + ":0"
	}
	if _, err := tx.ExecContext(ctx, sessionNameIndexDDL); err != nil {
		return false, fmt.Errorf("creating session title index: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT OR REPLACE INTO stats(key,value) VALUES(?, ?)", sessionNameIndexStateKey, value,
	); err != nil {
		return false, err
	}
	return hasSessions, nil
}

// buildSessionNameBatchTx indexes the next toolSubstringBatchRows sessions. It
// reports false when the title index has nothing left to build. The caller
// holds the write lock.
func buildSessionNameBatchTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT CAST(value AS TEXT) FROM stats WHERE key=?)", sessionNameIndexStateKey).Scan(&state); err != nil {
		return false, err
	}
	if !strings.HasPrefix(state.String, sessionNameIndexVersion+":") || state.String == sessionNameIndexReady {
		return false, nil
	}
	var after int64
	if _, err := fmt.Sscanf(state.String, sessionNameIndexVersion+":%d", &after); err != nil {
		return false, fmt.Errorf("invalid session title cursor %q", state.String)
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT max(rowid) FROM (SELECT rowid FROM sessions WHERE rowid > ? ORDER BY rowid LIMIT ?)",
		after, toolSubstringBatchRows,
	).Scan(&last); err != nil {
		return false, err
	}
	value := sessionNameIndexReady
	if last.Valid {
		value = fmt.Sprintf("%s:%d", sessionNameIndexVersion, last.Int64)
		// Triggers may already have listed sessions written since the build began.
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM "+sessionNameIndexTable+" WHERE rowid > ? AND rowid <= ?", after, last.Int64,
		); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO "+sessionNameIndexTable+`(rowid, name, first_message)
			SELECT rowid, COALESCE(display_name, session_name), first_message
			FROM sessions WHERE rowid > ? AND rowid <= ?`, after, last.Int64,
		); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=? WHERE key=?", value, sessionNameIndexStateKey); err != nil {
		return false, err
	}
	return true, nil
}

func hasSessionNameIndex(ctx context.Context, q recallQueryRower) bool {
	var ready bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM stats WHERE key=? AND CAST(value AS TEXT)=?)", sessionNameIndexStateKey, sessionNameIndexReady).Scan(&ready); err != nil || !ready {
		return false
	}
	var row sql.NullInt64
	return q.QueryRowContext(ctx, "SELECT (SELECT 1 FROM "+sessionNameIndexTable+" LIMIT 1)").Scan(&row) == nil
}

// sessionNameCandidates returns the title index query for literal, or "" when
// search should read every session: the index is not ready, the literal has no
// trigram, or it lists more than a substringIndexMaxShare share of sessions.
func (db *DB) sessionNameCandidates(ctx context.Context, tx *sql.Tx, literal string) (string, error) {
	query, ok := substringIndexQuery(literal)
	if !ok || !hasSessionNameIndex(ctx, tx) {
		return "", nil
	}
	var sessions int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions").Scan(&sessions); err != nil {
		return "", fmt.Errorf("sizing session title search: %w", err)
	}
	selective, err := db.substringIndexSelective(ctx, tx, sessionNameIndexTable, query, sessions)
	if err != nil || !selective {
		return "", err
	}
	return query, nil
}
