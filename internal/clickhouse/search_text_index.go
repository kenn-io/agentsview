package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/searchtext"
	"go.kenn.io/agentsview/internal/stringutil"
)

// contentSearchColumns lists the columns each content search source reads,
// spelled as in their text indexes. A lookup on a column without one misses
// matches.
var contentSearchColumns = map[string][]struct{ table, column string }{
	"messages":    {{"messages", "COALESCE(dialogue_text, content)"}, {"image_text", "text"}},
	"thinking":    {{"messages", "thinking_text"}},
	"tool_input":  {{"tool_calls", "input_json"}},
	"tool_result": {{"tool_calls", "result_content"}, {"tool_result_events", "content"}, {"image_text", "text"}},
}

func searchText(column string) string {
	return "replaceRegexpAll(" + column + ", '(?i)" + searchtext.InlineImagePattern + "', ' ')"
}

var (
	chDialogueText = searchText("COALESCE(m.dialogue_text, m.content)")
	chThinkingText = searchText("m.thinking_text")
	chInputText    = searchText("tc.input_json")
	chResultText   = searchText("tc.result_content")
	chEventText    = searchText("tre.content")
	chImageText    = searchText("it.text")
)

// textIndex indexes every three-character piece of a lowercased column, which
// finds the rows that could hold any literal of three characters or more,
// whatever word boundaries it crosses. lowerUTF8 folds every character ILIKE
// folds; lower misses some on older servers.
func textIndex(name, column string) indexSpec {
	return indexSpec{name: name, expr: "lowerUTF8(" + searchText(column) + ")", typ: "text(tokenizer = ngrams(3))"}
}

// textLookup returns the condition that the text named by its %[1]s verb could
// hold at least atLeast of literals, or "" when the text indexes cannot rule
// out any row.
func textLookup(literals []string, atLeast int) string {
	var held []string
	for _, literal := range literals {
		// Lowercase sigma depends on the letters around it, so text holding
		// the literal can have other pieces than the literal.
		if utf8.RuneCountInString(literal) < 3 || !utf8.ValidString(literal) || strings.ContainsAny(literal, "Σσς") {
			atLeast-- // Any row could hold it.
			continue
		}
		// The literal is search input. Hex keeps its quotes, backslashes, and
		// placeholder characters out of the SQL text. A longer literal's
		// prefix already selects few rows.
		held = append(held, fmt.Sprintf("hasAllTokens(lowerUTF8(%%[1]s), ngrams(lowerUTF8(unhex('%x')), 3))", stringutil.TruncateRunes(literal, 64, "")))
	}
	if atLeast <= 0 {
		return ""
	}
	// The count alone reads the text; the redundant OR lets ClickHouse answer
	// both from the index.
	return fmt.Sprintf("(%s) AND %s >= %d", strings.Join(held, " OR "), strings.Join(held, " + "), atLeast)
}

// couldHold is the condition that column passes lookup, a textLookup or "".
// It costs less than matching the text, so it goes first.
func couldHold(lookup, column string) string {
	if lookup == "" {
		return "true"
	}
	return fmt.Sprintf(lookup, column)
}

// candidateSessions is the external table a search of candidates reads.
const candidateSessions = "(SELECT id FROM content_search_sessions)"

// newestMatches returns the matches of f from f.Cursor up to one past f.Limit,
// in the order of a full scan: rows that pass exact, a textLookup, then messages
// holding every one of words, then one fewer, and so on, each list newest
// session first. search lists the matches of the filter it is given in the
// sessions its context allows. lookup narrows the rows it reads (couldHold);
// matched selects a ranked list, and is empty for rows holding the literals.
// When the text indexes cannot answer, search runs once over every session.
func newestMatches[T any](
	ctx context.Context, s *Store, f db.ContentSearchFilter, scopeWhere string, scopeArgs []any,
	exact string, words searchdb.ContentWords, search func(ctx context.Context, f db.ContentSearchFilter, lookup, matched string) ([]T, error),
) ([]T, error) {
	scanned := ""
	if len(words.Terms) > 0 {
		scanned = "n >= 1"
	}
	// A lookup misses matches in a table without the index, and costs more than
	// the scan in a part without it. These tables have only text indexes, and a
	// part gets them together (addSkipIndexes), so such a part stores no index
	// data. Scan older mirrors until their raw indexes are retired. Read-only
	// roles that cannot inspect system.data_skipping_indices also need a scan.
	var unbuilt uint64
	err := s.queryRowContext(ctx, `SELECT (SELECT count() FROM system.data_skipping_indices
		WHERE database = currentDatabase() AND name IN ('dialogue_pieces','thinking_pieces','input_pieces','result_pieces','content_pieces','text_pieces')) + count() FROM system.parts
		WHERE database = currentDatabase() AND table IN ('messages', 'tool_calls', 'tool_result_events', 'image_text')
			AND active AND rows > 0 AND secondary_indices_compressed_bytes = 0 AND NOT startsWith(name, 'patch-')`,
	).Scan(&unbuilt)
	if err != nil && !IsPermissionError(err) {
		return nil, fmt.Errorf("checking clickhouse text indexes: %w", err)
	}
	// Each list is read from its start, so the page is cut from the whole. A
	// cursor so large that want overflows is left to the scan.
	first, want := f, f.Cursor+f.Limit+1
	first.Cursor, first.Limit = 0, want-1
	// A swapped join would hold the matched text in memory.
	settings := chdriver.Settings{"query_plan_join_swap_table": "false"}
	scan := chdriver.Context(ctx, chdriver.WithSettings(settings))
	if err != nil || unbuilt > 0 || want < 0 {
		return search(scan, f, "", scanned)
	}
	var matches []T
	for held := len(words.Terms) + 1; held > 0 && len(matches) < want; held-- {
		lookup, matched := exact, ""
		if held <= len(words.Terms) {
			first.Sources = []string{"messages"}
			lookup, matched = textLookup(words.CandidatePrefixes(), held), fmt.Sprintf("tier = 1 AND n = %d", held)
		} else if f.Mode == "fts" && held > 1 {
			continue
		}
		if lookup == "" {
			return search(scan, f, "", scanned)
		}
		sources := first.Sources
		if first.SearchToolOutput() && !slices.Contains(sources, "messages") {
			sources = append(slices.Clone(sources), "messages")
		}
		ids, rows, err := s.contentCandidates(ctx, sources, scopeWhere, scopeArgs, lookup)
		if err != nil {
			return nil, err
		}
		// ClickHouse applies this filter wherever a query names the table, and
		// reads the listed sessions by primary key.
		const listed = `'session_id IN ` + candidateSessions + `'`
		filters := chdriver.WithSettings(chdriver.Settings{
			"additional_table_filters":   "{'messages':" + listed + ",'tool_calls':" + listed + ",'tool_result_events':" + listed + "}",
			"query_plan_join_swap_table": settings["query_plan_join_swap_table"],
		})
		// Search the fewest newest sessions whose candidate rows could fill
		// the page, and widen while too few of those rows match.
		var list []T
		n, found := 0, 0
		for reach := want - len(matches); n < len(ids) && len(matches)+len(list) < want; {
			for ; n < len(ids) && found < reach; n++ {
				found += rows[n]
			}
			table, err := usageSessionListTable("content_search_sessions", ids[:n])
			if err != nil {
				return nil, err
			}
			list, err = search(chdriver.Context(ctx, chdriver.WithExternalTable(table), filters), first, lookup, matched)
			if err != nil {
				return nil, err
			}
			// Read twice the rows that would do at the match rate so far.
			reach = found * max(4, 2*want/max(len(list), 1))
		}
		matches = append(matches, list...)
	}
	return matches[min(f.Cursor, len(matches)):min(want, len(matches))], nil
}

// contentCandidates lists the sessions with rows that pass lookup, newest
// first, and the number of those rows in each.
func (s *Store) contentCandidates(
	ctx context.Context, sources []string, scopeWhere string, scopeArgs []any, lookup string,
) (ids []string, rows []int, err error) {
	var branches []string
	for _, source := range sources {
		for _, c := range contentSearchColumns[source] {
			branches = append(branches, "SELECT session_id FROM "+c.table+" WHERE "+couldHold(lookup, searchText(c.column)))
		}
	}
	// final = 0 lets the lookup read only the index. It can name a session
	// whose matching row has since been replaced; the search reads current rows.
	found, err := s.queryContext(ctx, `
		SELECT s.id, c.n FROM (
			SELECT session_id, count() AS n FROM (`+strings.Join(branches, " UNION ALL ")+`)
			GROUP BY session_id SETTINGS final = 0
		) c JOIN sessions s ON s.id = c.session_id
		WHERE s.id IN (SELECT id FROM sessions WHERE `+scopeWhere+`)
		ORDER BY COALESCE(s.ended_at, s.started_at, s.created_at) DESC, s.id ASC`, scopeArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("clickhouse content search candidates: %w", err)
	}
	defer found.Close()
	for found.Next() {
		var id string
		var n int
		if err := found.Scan(&id, &n); err != nil {
			return nil, nil, fmt.Errorf("scanning clickhouse content search candidate: %w", err)
		}
		ids, rows = append(ids, id), append(rows, n)
	}
	return ids, rows, found.Err()
}
