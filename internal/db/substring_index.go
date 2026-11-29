package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
)

// The substring index lists, for each three-character sequence, the messages
// whose text contains it. A LIKE '%pattern%' search intersects the lists for
// the pattern's sequences instead of reading every message body. detail=none
// keeps only message IDs, about a fifth of the indexed text, and the search
// still applies its LIKE to each candidate, so the index only has to return
// a superset: it folds case for every script, while LIKE folds only ASCII.
// Dialogue text and thinking text get separate tables because a detail=none
// table cannot tell which column a sequence came from.
const schemaSubstringIndex = `
CREATE VIEW IF NOT EXISTS message_trigram_source AS
SELECT id, session_id, COALESCE(dialogue_text, content) AS content,
    thinking_text AS thinking FROM messages;
CREATE VIRTUAL TABLE IF NOT EXISTS message_trigram_fts USING fts5(
    content,
    content='message_trigram_source', content_rowid='id',
    tokenize='trigram', detail='none', columnsize=0
);
CREATE VIRTUAL TABLE IF NOT EXISTS thinking_trigram_fts USING fts5(
    thinking,
    content='message_trigram_source', content_rowid='id',
    tokenize='trigram', detail='none', columnsize=0
);
CREATE TRIGGER IF NOT EXISTS messages_trigram_ai AFTER INSERT ON messages BEGIN
    INSERT INTO message_trigram_fts(rowid, content)
        VALUES (new.id, COALESCE(new.dialogue_text, new.content));
    INSERT INTO thinking_trigram_fts(rowid, thinking) VALUES (new.id, new.thinking_text);
END;
` + messagesTrigramADTriggerDDL + `
CREATE TRIGGER IF NOT EXISTS messages_trigram_au
AFTER UPDATE OF content, dialogue_text, thinking_text ON messages BEGIN
    INSERT INTO message_trigram_fts(message_trigram_fts, rowid, content)
        SELECT 'delete', old.id, COALESCE(old.dialogue_text, old.content)
        WHERE COALESCE(old.dialogue_text, old.content) IS NOT COALESCE(new.dialogue_text, new.content);
    INSERT INTO message_trigram_fts(rowid, content)
        SELECT new.id, COALESCE(new.dialogue_text, new.content)
        WHERE COALESCE(old.dialogue_text, old.content) IS NOT COALESCE(new.dialogue_text, new.content);
    INSERT INTO thinking_trigram_fts(thinking_trigram_fts, rowid, thinking)
        SELECT 'delete', old.id, old.thinking_text WHERE old.thinking_text IS NOT new.thinking_text;
    INSERT INTO thinking_trigram_fts(rowid, thinking)
        SELECT new.id, new.thinking_text WHERE old.thinking_text IS NOT new.thinking_text;
END;
`

// messagesTrigramADTriggerDDL is dropped and restored around bulk session
// deletes, like messagesADTriggerDDL.
const messagesTrigramADTriggerDDL = `
CREATE TRIGGER IF NOT EXISTS messages_trigram_ad AFTER DELETE ON messages BEGIN
    INSERT INTO message_trigram_fts(message_trigram_fts, rowid, content)
        VALUES ('delete', old.id, COALESCE(old.dialogue_text, old.content));
    INSERT INTO thinking_trigram_fts(thinking_trigram_fts, rowid, thinking)
        VALUES ('delete', old.id, old.thinking_text);
END;
`

// substringIndexBulkDeleteSQL removes one session's rows from both tables
// before its messages are deleted with messages_trigram_ad dropped.
var substringIndexBulkDeleteSQL = []string{
	`INSERT INTO message_trigram_fts(message_trigram_fts, rowid, content)
	 SELECT 'delete', id, content FROM message_trigram_source WHERE session_id = ?`,
	`INSERT INTO thinking_trigram_fts(thinking_trigram_fts, rowid, thinking)
	 SELECT 'delete', id, thinking FROM message_trigram_source WHERE session_id = ?`,
}

var dropSubstringIndexSQL = []string{
	"DROP TRIGGER IF EXISTS messages_trigram_ai",
	"DROP TRIGGER IF EXISTS messages_trigram_ad",
	"DROP TRIGGER IF EXISTS messages_trigram_au",
	"DROP TABLE IF EXISTS message_trigram_fts",
	"DROP TABLE IF EXISTS thinking_trigram_fts",
	"DROP VIEW IF EXISTS message_trigram_source",
}

const (
	toolSubstringStateKey  = "tool_substring_index_ready"
	toolSubstringVersion   = "1"
	toolSubstringReady     = toolSubstringVersion + ":ready"
	toolSubstringBatchRows = 1024
)

type toolSubstringField struct{ index, source, column string }

var toolSubstringFields = []toolSubstringField{
	{"tool_input_trigram_fts", "tool_calls", "input_json"},
	{"tool_result_trigram_fts", "tool_calls", "result_content"},
	{"tool_event_trigram_fts", "tool_result_events", "content"},
}

// toolSubstringBuiltSQL identifies rows the builder has already passed. A
// missing or unrecognized state keeps the existing trigger behavior.
func toolSubstringBuiltSQL(field int, idExpr string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM stats WHERE key='%s'
 AND CAST(value AS TEXT) LIKE '1:%%:%%' AND
 (CAST(substr(value, 3, instr(substr(value, 3), ':') - 1) AS INTEGER) < %d
 OR (CAST(substr(value, 3, instr(substr(value, 3), ':') - 1) AS INTEGER) = %d
 AND %s > CAST(substr(value, 3 + instr(substr(value, 3), ':')) AS INTEGER))))`, toolSubstringStateKey, field, field, idExpr)
}

func toolSubstringDDL(field int, f toolSubstringField) string {
	return fmt.Sprintf(`CREATE VIRTUAL TABLE IF NOT EXISTS %[1]s USING fts5(%[3]s, content='', contentless_delete=1, tokenize='trigram', detail='none');
CREATE TRIGGER IF NOT EXISTS %[1]s_ai AFTER INSERT ON %[2]s WHEN %[4]s BEGIN
 INSERT INTO %[1]s(rowid, %[3]s) VALUES(new.id, new.%[3]s); END;
CREATE TRIGGER IF NOT EXISTS %[1]s_ad AFTER DELETE ON %[2]s WHEN %[5]s BEGIN
 DELETE FROM %[1]s WHERE rowid=old.id; END;
CREATE TRIGGER IF NOT EXISTS %[1]s_au AFTER UPDATE OF %[3]s ON %[2]s WHEN old.%[3]s IS NOT new.%[3]s AND %[5]s BEGIN
 DELETE FROM %[1]s WHERE rowid=old.id;
 INSERT INTO %[1]s(rowid, %[3]s) VALUES(new.id, new.%[3]s); END;`, f.index, f.source, f.column, toolSubstringBuiltSQL(field, "new.id"), toolSubstringBuiltSQL(field, "old.id"))
}

func dropToolSubstringSQL() []string {
	var stmts []string
	for _, f := range toolSubstringFields {
		for _, suffix := range []string{"_ai", "_ad", "_au"} {
			stmts = append(stmts, "DROP TRIGGER IF EXISTS "+f.index+suffix)
		}
		stmts = append(stmts, "DROP TABLE IF EXISTS "+f.index)
	}
	return stmts
}

func hasToolSubstringIndex(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) bool {
	var ready bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM stats WHERE key=? AND CAST(value AS TEXT)=?)", toolSubstringStateKey, toolSubstringReady).Scan(&ready); err != nil || !ready {
		return false
	}
	var input, result, event sql.NullInt64
	err := q.QueryRowContext(ctx, "SELECT (SELECT 1 FROM tool_input_trigram_fts LIMIT 1), (SELECT 1 FROM tool_result_trigram_fts LIMIT 1), (SELECT 1 FROM tool_event_trigram_fts LIMIT 1)").Scan(&input, &result, &event)
	return err == nil
}

// prepareToolSubstringIndex creates missing tables and resumes incomplete builds.
func prepareToolSubstringIndex(ctx context.Context, w *writerHandle) (bool, error) {
	var available bool
	if err := w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_module_list WHERE name='fts5')`).Scan(&available); err != nil {
		return false, err
	}
	if !available {
		return false, nil
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Lock before reading state so concurrent builders cannot stale the snapshot.
	if _, err = tx.ExecContext(ctx, "UPDATE stats SET value=value WHERE key=?", toolSubstringStateKey); err != nil {
		return false, err
	}
	var count int
	var state sql.NullString
	if err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')), (SELECT CAST(value AS TEXT) FROM stats WHERE key=?)`, toolSubstringStateKey).Scan(&count, &state); err != nil {
		return false, err
	}
	if state.Valid && !strings.HasPrefix(state.String, toolSubstringVersion+":") {
		return false, tx.Commit()
	}
	reparsePending, err := scopedUpgradePending(ctx, tx)
	if err != nil {
		return false, err
	}
	if !reparsePending && count == len(toolSubstringFields) && state.Valid && state.String == toolSubstringReady {
		return false, tx.Commit()
	}
	if count != len(toolSubstringFields) || (reparsePending && state.Valid && state.String != toolSubstringVersion+":0:0") {
		for _, stmt := range dropToolSubstringSQL() {
			if _, err = tx.ExecContext(ctx, stmt); err != nil {
				return false, err
			}
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM stats WHERE key=?", toolSubstringStateKey); err != nil {
			return false, err
		}
	}
	// A pending build may have been created by a version with ungated triggers.
	for field, f := range toolSubstringFields {
		for _, suffix := range []string{"_ai", "_ad", "_au"} {
			if _, err = tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+f.index+suffix); err != nil {
				return false, err
			}
		}
		if _, err = tx.ExecContext(ctx, toolSubstringDDL(field, f)); err != nil {
			return false, err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO stats(key,value) VALUES(?, ?)", toolSubstringStateKey, toolSubstringVersion+":0:0"); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

type toolSubstringCursor struct {
	field int
	id    int64
}

var errToolIndexReparsePending = errors.New("tool search index waits for scoped upgrade")

// buildToolSubstringBatch bounds each transaction by bytes and source rows.
// Triggers leave rows above the cursor for the builder to index.
func buildToolSubstringBatch(ctx context.Context, w *writerHandle) (bool, error) {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Acquire the write lock before reading the cursor, so concurrent builders
	// wait for the latest committed state instead of upgrading a stale snapshot.
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=value WHERE key=?", toolSubstringStateKey); err != nil {
		return false, err
	}
	var state sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT CAST(value AS TEXT) FROM stats WHERE key=?)", toolSubstringStateKey).Scan(&state); err != nil {
		return false, err
	}
	if !strings.HasPrefix(state.String, toolSubstringVersion+":") {
		return false, fmt.Errorf("unknown tool substring index version %q", state.String)
	}
	if state.String == toolSubstringReady {
		return true, tx.Commit()
	}
	pending, err := scopedUpgradePending(ctx, tx)
	if err != nil {
		return false, err
	}
	if pending {
		return false, errToolIndexReparsePending
	}
	var next toolSubstringCursor
	if _, err := fmt.Sscanf(state.String, toolSubstringVersion+":%d:%d", &next.field, &next.id); err != nil {
		return false, fmt.Errorf("invalid tool substring cursor %q", state.String)
	}
	for next.field < len(toolSubstringFields) {
		f := toolSubstringFields[next.field]
		rows, err := tx.QueryContext(ctx, "SELECT id, length(CAST("+f.column+" AS BLOB)) FROM "+f.source+" WHERE id > ? ORDER BY id", next.id)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		var last, size int64
		count := 0
		for rows.Next() {
			var id int64
			var n sql.NullInt64
			if err = rows.Scan(&id, &n); err != nil {
				break
			}
			if last != 0 && size+n.Int64 > 1<<20 {
				break
			}
			last = id
			size += n.Int64
			count++
			if count >= toolSubstringBatchRows || size >= 1<<20 {
				break
			}
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return false, err
		}
		if last == 0 {
			// Older triggers may have indexed rows beyond the cursor that were
			// deleted before this build resumed.
			if _, err = tx.ExecContext(ctx, "DELETE FROM "+f.index+" WHERE rowid > ?", next.id); err != nil {
				return false, err
			}
			next.field++
			next.id = 0
			continue
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+f.index+" WHERE rowid > ? AND rowid <= ?", next.id, last); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO "+f.index+"(rowid, "+f.column+") SELECT id, "+f.column+" FROM "+f.source+" WHERE id > ? AND id <= ?", next.id, last); err != nil {
			return false, err
		}
		next.id = last
		if _, err := tx.ExecContext(ctx, "UPDATE stats SET value=? WHERE key=?", fmt.Sprintf("%s:%d:%d", toolSubstringVersion, next.field, next.id), toolSubstringStateKey); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, "UPDATE stats SET value=? WHERE key=?", toolSubstringReady, toolSubstringStateKey); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ensureSubstringIndex builds the substring index once for an archive that
// lacks it, after column migrations have added thinking_text. The build reads
// every message body, so a large archive waits for it on the first writable
// open after an upgrade. Builds without FTS5 keep scanning bodies.
func ensureSubstringIndex(ctx context.Context, w *writerHandle, progress OpenProgressFunc, deferBuild bool) (bool, error) {
	var available, exists bool
	if err := w.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM pragma_module_list WHERE name = 'fts5'),
			EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='message_trigram_fts')`,
	).Scan(&available, &exists); err != nil {
		return false, fmt.Errorf("checking substring index: %w", err)
	}
	if !available || exists {
		return false, nil
	}
	if deferBuild {
		var hasMessages bool
		if err := w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages)`).Scan(&hasMessages); err != nil {
			return false, fmt.Errorf("checking messages for substring index: %w", err)
		}
		if hasMessages {
			return true, nil
		}
	}
	progress.report("Building substring search index")
	log.Print("building SQLite substring search index; scanning all messages")
	return false, rebuildSubstringIndex(ctx, w)
}

// rebuildSubstringIndex replaces the index, its triggers, and its contents in
// one transaction, so readers see either no index or a complete one.
func rebuildSubstringIndex(ctx context.Context, w *writerHandle) error {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := append(append([]string{}, dropSubstringIndexSQL...),
		schemaSubstringIndex,
		"INSERT INTO message_trigram_fts(message_trigram_fts) VALUES('rebuild')",
		"INSERT INTO thinking_trigram_fts(thinking_trigram_fts) VALUES('rebuild')",
	)
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("building substring index: %w", err)
		}
	}
	return tx.Commit()
}

// hasSubstringIndex reports whether both index tables exist and load on this
// connection. Archives that a writable open has not upgraded yet, and bulk
// imports that dropped the index, fall back to scanning bodies.
func (db *DB) hasSubstringIndex(ctx context.Context) bool {
	_, err := db.getReader().Exec(ctx,
		"SELECT (SELECT 1 FROM message_trigram_fts LIMIT 1), (SELECT 1 FROM thinking_trigram_fts LIMIT 1)")
	return err == nil
}

// substringIndexDropped reports whether err came from a query that named a
// substring index table after DropFTS removed it.
func substringIndexDropped(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no such table: message_trigram_fts") ||
		strings.Contains(msg, "no such table: thinking_trigram_fts") ||
		strings.Contains(msg, "no such table: tool_input_trigram_fts") ||
		strings.Contains(msg, "no such table: tool_result_trigram_fts") ||
		strings.Contains(msg, "no such table: tool_event_trigram_fts")
}

// searchWithSubstringCandidates chooses index filters for literals and runs
// search with them. An archive import can drop the index between those
// steps, because each query reads its own snapshot, so a search that then
// names a missing index table runs once more. The second attempt finds no
// index and scans.
func searchWithSubstringCandidates[T any](
	ctx context.Context, db *DB, f ContentSearchFilter, literals []string,
	search func(substringCandidateFilters) (T, error),
) (T, error) {
	attempt := func() (T, error) {
		candidates, err := db.substringCandidates(ctx, f, literals)
		if err != nil {
			var zero T
			return zero, err
		}
		return search(candidates)
	}
	return retryWhenSubstringIndexDropped(attempt)
}

// retryWhenSubstringIndexDropped runs attempt, and runs it once more when it
// named a substring index table an archive import dropped after the attempt
// chose to use the index. The second attempt finds no index and scans.
func retryWhenSubstringIndexDropped[T any](attempt func() (T, error)) (T, error) {
	out, err := attempt()
	if substringIndexDropped(err) {
		return attempt()
	}
	return out, err
}

// maxSubstringIndexTrigrams bounds the lists one lookup intersects. Fewer
// sequences only widen the candidate set, which the LIKE check then narrows.
const maxSubstringIndexTrigrams = 32

// substringIndexQuery returns a case-insensitive FTS5 query for the literals.
// It reports false when none has a trigram the index can look up.
func substringIndexQuery(literals ...string) (string, bool) {
	seen := make(map[string]struct{})
	var terms []string
	var runs [][]rune
	for _, literal := range literals {
		runes := []rune(literal)
		if len(runes) >= 3 && !strings.ContainsRune(literal, 0) {
			runs = append(runs, runes)
		}
	}
	for offset := 0; len(runs) > 0 && len(terms) < maxSubstringIndexTrigrams; offset++ {
		remaining := runs[:0]
		for _, run := range runs {
			if offset+3 > len(run) {
				continue
			}
			remaining = append(remaining, run)
			trigram := string(run[offset : offset+3])
			if _, ok := seen[trigram]; ok {
				continue
			}
			seen[trigram] = struct{}{}
			terms = append(terms, `"`+strings.ReplaceAll(trigram, `"`, `""`)+`"`)
			if len(terms) == maxSubstringIndexTrigrams {
				break
			}
		}
		runs = remaining
	}
	return strings.Join(terms, " AND "), len(terms) > 0
}

// substringFilter is an optional SQL condition and its arguments.
type substringFilter struct {
	sql  string
	args []any
}

// substringCandidateFilters limit content search branches to indexed candidates.
type substringCandidateFilters struct {
	message, thinking, toolInput, toolResult, toolEvent substringFilter
}

// substringIndexMaxShare is the largest fraction, as 1/n, of source rows in
// a search's scope that the index may list before the branch scans instead.
const substringIndexMaxShare = 4

// substringCandidates returns conditions for rows that may contain the
// literals, ignoring case. A branch scans when its index is unavailable, the
// literal is too short, or candidates exceed a quarter of its scoped rows.
// Candidate counts use the whole index; tool thresholds use the session scope.
func (db *DB) substringCandidates(
	ctx context.Context, f ContentSearchFilter, literals []string,
) (substringCandidateFilters, error) {
	var out substringCandidateFilters
	if f.SessionID != "" {
		return out, nil
	}
	query, ok := substringIndexQuery(literals...)
	if !ok {
		return out, nil
	}
	scope, scopeArgs := sessionScopeSubquery(f)
	messageIndex := (hasSource(f, "messages") || hasSource(f, "thinking")) && db.hasSubstringIndex(ctx)
	var scopeMessages int64
	if messageIndex {
		var err error
		scopeMessages, err = db.substringScopeMessages(ctx, "(SELECT id AS session_id, message_count FROM sessions) WHERE "+scope, scopeArgs)
		if err != nil {
			return out, err
		}
	}
	for _, branch := range []struct {
		table  string
		source string
		filter *substringFilter
	}{
		{"message_trigram_fts", "messages", &out.message},
		{"thinking_trigram_fts", "thinking", &out.thinking},
	} {
		if !messageIndex || !hasSource(f, branch.source) {
			continue
		}
		selective, err := db.substringIndexSelective(ctx, branch.table, query, scopeMessages)
		if err != nil {
			return out, err
		}
		if !selective {
			continue
		}
		*branch.filter = substringFilter{
			sql:  " AND m.id IN (SELECT rowid FROM " + branch.table + " WHERE " + branch.table + " MATCH ?)",
			args: []any{query},
		}
	}
	if f.Mode != "regex" && hasToolSubstringIndex(ctx, db.getReader()) {
		for _, branch := range []struct {
			field         toolSubstringField
			source, alias string
			filter        *substringFilter
		}{
			{toolSubstringFields[0], "tool_input", "tc", &out.toolInput},
			{toolSubstringFields[1], "tool_result", "tc", &out.toolResult},
			{toolSubstringFields[2], "tool_result", "tre", &out.toolEvent},
		} {
			if !hasSource(f, branch.source) {
				continue
			}
			selective, err := db.toolSubstringIndexSelective(ctx, branch.field, query, scope, scopeArgs)
			if err != nil {
				return out, err
			}
			if !selective {
				continue
			}
			*branch.filter = substringFilter{sql: " AND " + branch.alias + ".id IN (SELECT rowid FROM " + branch.field.index + " WHERE " + branch.field.index + " MATCH ?)", args: []any{query}}
		}
	}
	return out, nil
}

// Grow both counts together so neither traverses a large archive when the
// other count already decides whether the index is selective.
func (db *DB) toolSubstringIndexSelective(ctx context.Context, field toolSubstringField, query, scope string, scopeArgs []any) (bool, error) {
	for limit := int64(2); ; limit *= 2 {
		var listed int64
		if err := db.getReader().QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+field.index+` WHERE `+field.index+` MATCH ? LIMIT ?)`, query, limit).Scan(&listed); err != nil {
			return false, fmt.Errorf("counting substring candidates: %w", err)
		}
		if listed == 0 {
			return true, nil
		}
		if listed > math.MaxInt64/substringIndexMaxShare {
			return false, nil
		}
		var rows int64
		args := append(append([]any(nil), scopeArgs...), listed*substringIndexMaxShare)
		if err := db.getReader().QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+field.source+` WHERE `+scope+` LIMIT ?)`, args...).Scan(&rows); err != nil {
			return false, fmt.Errorf("sizing tool substring scope: %w", err)
		}
		if rows < listed*substringIndexMaxShare {
			return false, nil
		}
		if listed < limit {
			return true, nil
		}
	}
}

// substringScopeMessages sums message_count over the sessions that from,
// a FROM clause with its WHERE, selects.
func (db *DB) substringScopeMessages(ctx context.Context, from string, args []any) (int64, error) {
	var scopeMessages int64
	if err := db.getReader().QueryRow(ctx,
		`SELECT COALESCE(SUM(message_count), 0) FROM `+from, args...,
	).Scan(&scopeMessages); err != nil {
		return 0, fmt.Errorf("sizing substring search scope: %w", err)
	}
	return scopeMessages, nil
}

// substringIndexSelective reports whether table lists at most a
// substringIndexMaxShare share of scopeRows for query. The capped count stops
// as soon as it passes that share.
func (db *DB) substringIndexSelective(
	ctx context.Context, table, query string, scopeRows int64,
) (bool, error) {
	limit := scopeRows / substringIndexMaxShare
	var listed int64
	if err := db.getReader().QueryRow(ctx,
		`SELECT count(*) FROM (SELECT 1 FROM `+table+` WHERE `+table+` MATCH ? LIMIT ?)`,
		query, limit+1,
	).Scan(&listed); err != nil {
		return false, fmt.Errorf("counting substring candidates: %w", err)
	}
	return listed <= limit, nil
}

// termsIndexQueries returns the substring index query for each term the
// index lists selectively within a terms search's scope. Terms it cannot
// look up, or lists for more than a quarter of the scope's messages, keep
// the session prefilter's scan.
func (db *DB) termsIndexQueries(
	ctx context.Context, f ContentSearchFilter, terms []string,
) (map[string]string, error) {
	if f.SessionID != "" || !db.hasSubstringIndex(ctx) {
		return nil, nil
	}
	where, args := termsScopeSQL(f, SQLiteQueryDialect())
	scopeMessages, err := db.substringScopeMessages(ctx, "sessions WHERE "+where, args)
	if err != nil {
		return nil, err
	}
	indexed := make(map[string]string, len(terms))
	for _, term := range terms {
		query, ok := substringIndexQuery(term)
		if !ok {
			continue
		}
		selective, err := db.substringIndexSelective(ctx, "message_trigram_fts", query, scopeMessages)
		if err != nil {
			return nil, err
		}
		if selective {
			indexed[term] = query
		}
	}
	return indexed, nil
}
