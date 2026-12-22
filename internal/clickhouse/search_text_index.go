package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/stringutil"
)

// The text indexes hold every three-character piece of the lowercased text
// content search reads, so they answer "which rows could contain this
// substring" for any literal of three characters or more, whatever word
// boundaries it crosses.
const (
	textIndexGram      = 3
	textIndexTokenizer = "ngrams(3)"
	// textIndexMaxRunes bounds the literal looked up. A longer literal's
	// prefix already selects few rows.
	textIndexMaxRunes = 64
	// textIndexReadyKeyBase plus a table name is the sync_metadata key that
	// records which parts of the table predate its text indexes; see
	// ensureTextIndexes.
	textIndexReadyKeyBase = "agentsview_text_index_after"
	// contentSearchSessions names the external table of candidate sessions.
	contentSearchSessions = "content_search_sessions"
	contentSearchListed   = " IN (SELECT id FROM " + contentSearchSessions + ")"
	// minCandidateGrowth widens a search whose candidate rows held too few
	// matches.
	minCandidateGrowth = 4
)

// textIndex indexes the pieces of one column expression. lowerUTF8 folds
// every character ILIKE folds; lower would miss some on older servers.
func textIndex(name, column string) indexSpec {
	return indexSpec{
		name: name,
		expr: "lowerUTF8(" + column + ")",
		typ:  "text(tokenizer = " + textIndexTokenizer + ")",
	}
}

// Columns content search matches, as their text indexes spell them.
const (
	messageDialogueColumn = "COALESCE(dialogue_text, content)"
	messageThinkingColumn = "thinking_text"
	toolInputColumn       = "input_json"
	toolResultColumn      = "result_content"
	resultEventColumn     = "content"
)

func textIndexReadyKey(table string) string { return archiveMetadataKey(textIndexReadyKeyBase, table) }

// readTextIndexMarkers returns the recorded markers by key; see
// ensureTextIndexes.
func readTextIndexMarkers(ctx context.Context, conn *sql.DB) (map[string]string, error) {
	var keys []string
	for _, t := range mirrorTables {
		if len(t.textIndexes) > 0 {
			keys = append(keys, textIndexReadyKey(t.name))
		}
	}
	return readMetadata(ctx, conn, keys...)
}

// ensureTextIndexes adds each table's missing text indexes and builds them
// for the parts already written, as one background mutation per table. The
// recorded marker is the highest block number the table had once the indexes
// existed: a part whose data version is above it was either written with the
// indexes or has been through the build.
func ensureTextIndexes(ctx context.Context, conn *sql.DB) error {
	recorded, err := readTextIndexMarkers(ctx, conn)
	if err != nil {
		return err
	}
	for _, t := range mirrorTables {
		if len(t.textIndexes) == 0 {
			continue
		}
		key := textIndexReadyKey(t.name)
		if recorded[key] != "" {
			continue
		}
		var add, build []string
		for _, i := range t.textIndexes {
			add = append(add, "ADD INDEX IF NOT EXISTS "+i.definition())
			build = append(build, "MATERIALIZE INDEX "+i.name)
		}
		if _, err := conn.ExecContext(ctx, "ALTER TABLE "+t.name+" "+strings.Join(add, ", ")); err != nil {
			return fmt.Errorf("adding clickhouse text indexes to %s: %w", t.name, err)
		}
		var after uint64
		if err := conn.QueryRowContext(ctx, `
			SELECT max(greatest(data_version, toUInt64(max_block_number))) FROM system.parts
			WHERE database = currentDatabase() AND table = ? AND active`, t.name).Scan(&after); err != nil {
			return fmt.Errorf("reading clickhouse %s parts: %w", t.name, err)
		}
		if after > 0 {
			if _, err := conn.ExecContext(ctx, "ALTER TABLE "+t.name+" "+strings.Join(build, ", ")); err != nil {
				return fmt.Errorf("building clickhouse text indexes of %s: %w", t.name, err)
			}
		}
		if err := writeMetadata(ctx, conn, map[string]string{key: strconv.FormatUint(after, 10)}); err != nil {
			return err
		}
	}
	return nil
}

// textIndexesReady reports whether every part of the searched tables has its
// text indexes. A part without them would be scanned in full, which costs
// more than the search the indexes replace.
func (s *Store) textIndexesReady(ctx context.Context) (bool, error) {
	recorded, err := readTextIndexMarkers(ctx, s.conn)
	if err != nil {
		return false, err
	}
	var pending []string
	var args []any
	for _, t := range mirrorTables {
		if len(t.textIndexes) == 0 {
			continue
		}
		value := recorded[textIndexReadyKey(t.name)]
		if value == "" {
			return false, nil
		}
		after, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return false, fmt.Errorf("parsing clickhouse text index marker of %s: %w", t.name, err)
		}
		pending = append(pending, "(table = ? AND data_version <= ?)")
		args = append(args, t.name, after)
	}
	var unbuilt uint64
	if err := s.queryRowContext(ctx, `
		SELECT count() FROM system.parts
		WHERE database = currentDatabase() AND active AND rows > 0
			AND NOT startsWith(name, 'patch-') AND (`+strings.Join(pending, " OR ")+`)`, args...,
	).Scan(&unbuilt); err != nil {
		return false, fmt.Errorf("checking clickhouse text indexes: %w", err)
	}
	return unbuilt == 0, nil
}

// textLookup names text a match must hold: at least atLeast of literals.
type textLookup struct {
	literals []string
	atLeast  int
}

// lookupAll requires every literal.
func lookupAll(literals ...string) textLookup {
	return textLookup{literals: literals, atLeast: len(literals)}
}

// indexed drops the literals the text indexes cannot look up, assuming a row
// holds them. It reports false when the rest no longer rule out any row.
func (l textLookup) indexed() (textLookup, bool) {
	kept := textLookup{atLeast: l.atLeast}
	for _, literal := range l.literals {
		// Lowercase sigma depends on the letters around it, so text holding
		// the literal can have other pieces than the literal.
		if utf8.RuneCountInString(literal) < textIndexGram || !utf8.ValidString(literal) ||
			strings.ContainsAny(literal, "Σσς") {
			kept.atLeast--
			continue
		}
		kept.literals = append(kept.literals, stringutil.TruncateRunes(literal, textIndexMaxRunes, ""))
	}
	return kept, kept.atLeast > 0
}

// predicate matches rows whose column could hold the text. l must be indexed.
func (l textLookup) predicate(column string) string {
	held := make([]string, len(l.literals))
	for i, literal := range l.literals {
		// The literal is search input. Hex keeps its quotes, backslashes, and
		// placeholder characters out of the SQL text.
		//
		// Without the tokenizer argument, a part that lacks the index, or a
		// table without one, splits its text into words and misses matches.
		held[i] = fmt.Sprintf("hasAllTokens(lowerUTF8(%s), ngrams(lowerUTF8(unhex('%x')), %d), '%s')",
			column, literal, textIndexGram, textIndexTokenizer)
	}
	if l.atLeast == len(held) {
		return strings.Join(held, " AND ")
	}
	anyHeld := "(" + strings.Join(held, " OR ") + ")"
	if l.atLeast == 1 {
		return anyHeld
	}
	// The count alone reads the column; the redundant OR lets ClickHouse
	// answer both from the index.
	return anyHeld + " AND " + strings.Join(held, " + ") + " >= " + strconv.Itoa(l.atLeast)
}

// candidateSession is a session some of whose rows could match, with the
// number of those rows.
type candidateSession struct {
	id   string
	rows int
}

// contentCandidates lists the sessions of within that could hold a match for
// f, newest first, in the order content search pages them. text must be
// indexed. It reports false while the text indexes are being built.
func (s *Store) contentCandidates(
	ctx context.Context, f db.ContentSearchFilter, within contentSessions, text textLookup,
) ([]candidateSession, bool, error) {
	ready, err := s.textIndexesReady(ctx)
	if err != nil || !ready {
		return nil, false, err
	}
	var branches []string
	add := func(table, column string) {
		branches = append(branches, "SELECT session_id FROM "+table+" WHERE "+text.predicate(column))
	}
	if slices.Contains(f.Sources, "messages") {
		add("messages", messageDialogueColumn)
	}
	if slices.Contains(f.Sources, "thinking") {
		add("messages", messageThinkingColumn)
	}
	if slices.Contains(f.Sources, "tool_input") {
		add("tool_calls", toolInputColumn)
	}
	if slices.Contains(f.Sources, "tool_result") {
		if !f.FailedOnly {
			add("tool_calls", toolResultColumn)
		}
		add("tool_result_events", resultEventColumn)
	}
	if slices.Contains(f.Sources, "messages") || slices.Contains(f.Sources, "tool_result") {
		// image_text is small enough to read without an index.
		add("image_text", "text")
	}
	// final = 0 lets the lookup read only the index. It can name a session
	// whose matching row has since been replaced; the search that follows
	// reads the current rows.
	rows, err := s.queryContext(ctx, `
		SELECT s.id, c.n FROM (
			SELECT session_id, count() AS n FROM (`+strings.Join(branches, " UNION ALL ")+`)
			GROUP BY session_id SETTINGS final = 0
		) c JOIN sessions s ON s.id = c.session_id
		WHERE s.id IN (SELECT id FROM sessions WHERE `+within.where+`)
		ORDER BY COALESCE(s.ended_at, s.started_at, s.created_at) DESC, s.id ASC`, within.args...)
	if err != nil {
		return nil, false, fmt.Errorf("clickhouse content search candidates: %w", err)
	}
	defer rows.Close()
	var out []candidateSession
	for rows.Next() {
		var c candidateSession
		if err := rows.Scan(&c.id, &c.rows); err != nil {
			return nil, false, fmt.Errorf("scanning clickhouse content search candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, true, rows.Err()
}

// contentSessions is the set of sessions a content search reads.
type contentSessions struct {
	// where and args filter the sessions table.
	where string
	args  []any
	// messages and events are what matched tool calls and events join. With
	// candidate sessions they hold only those sessions' rows: ClickHouse
	// would otherwise load the whole joined table.
	messages, events string
	// text is what a matching row holds, when the sessions came from it.
	text textLookup
}

// rows names the rows of table to search for text in column. With candidate
// sessions these are the rows the text index names, so the text of others is
// not read.
func (c contentSessions) rows(table, column string) string {
	if c.text.atLeast == 0 {
		return table
	}
	return "(SELECT * FROM " + table + " WHERE session_id" + contentSearchListed + " AND " + c.text.predicate(column) + ")"
}

// allContentSessions reads every session f selects.
func allContentSessions(f db.ContentSearchFilter) contentSessions {
	where, args := contentScope(f)
	return contentSessions{where: where, args: args, messages: "messages", events: "tool_result_events"}
}

// candidateContentSessions reads only the given sessions, and in them the rows
// that could hold text. It returns the context to run its queries under.
func candidateContentSessions(
	ctx context.Context, candidates []candidateSession, text textLookup,
) (context.Context, contentSessions, error) {
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.id
	}
	table, err := usageSessionListTable(contentSearchSessions, ids)
	if err != nil {
		return nil, contentSessions{}, err
	}
	return chdriver.Context(ctx, chdriver.WithExternalTable(table)), contentSessions{
		where:    "id" + contentSearchListed,
		messages: "(SELECT * FROM messages WHERE session_id" + contentSearchListed + ")",
		events:   "(SELECT * FROM tool_result_events WHERE session_id" + contentSearchListed + ")",
		text:     text,
	}, nil
}

// newestMatches returns at least want leading matches of a search ordered by
// session, newest first, or all of them. search returns the matches within
// the given sessions in that order. Only the newest candidate sessions can
// hold the leading matches, so it searches the fewest that have enough
// candidate rows, and widens when too few of those rows match. It reports
// false when the text indexes cannot answer.
func newestMatches[T any](
	ctx context.Context, s *Store, f db.ContentSearchFilter, within contentSessions, text textLookup, want int,
	search func(context.Context, contentSessions) ([]T, error),
) ([]T, bool, error) {
	text, ok := text.indexed()
	if !ok {
		return nil, false, nil
	}
	candidates, ok, err := s.contentCandidates(ctx, f, within, text)
	if err != nil || !ok || len(candidates) == 0 {
		return nil, ok, err
	}
	for rows := want; ; {
		n := newestWithRows(candidates, rows)
		searchCtx, sessions, err := candidateContentSessions(ctx, candidates[:n], text)
		if err != nil {
			return nil, false, err
		}
		matches, err := search(searchCtx, sessions)
		if err != nil {
			return nil, false, err
		}
		if len(matches) >= want || n == len(candidates) {
			return matches, true, nil
		}
		// Read twice the rows that would do at the match rate so far.
		rows *= max(minCandidateGrowth, 2*want/max(len(matches), 1))
	}
}

// newestWithRows returns how many leading candidates hold at least want
// rows between them.
func newestWithRows(candidates []candidateSession, want int) int {
	rows := 0
	for i, c := range candidates {
		if rows += c.rows; rows >= want {
			return i + 1
		}
	}
	return len(candidates)
}
