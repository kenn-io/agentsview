package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/agentsview/internal/textfold"
)

// contentSearchColumns lists the columns each content search source reads,
// spelled as in their text indexes. A lookup on a column without one misses
// matches.
// toolOutputColumns keys standalone tool output, which is stored as messages
// and matched by case.
const toolOutputColumns = "tool_output"

var contentSearchColumns = map[string][]struct {
	table, column string
	lookup        func(contentLookups) string
}{
	"messages": {
		{"messages", "COALESCE(dialogue_text, content)", ordinaryLookup},
		{"image_text", "text", ordinaryLookup},
	},
	"thinking":        {{"messages", "thinking_text", ordinaryLookup}},
	toolOutputColumns: {{"messages", "COALESCE(dialogue_text, content)", imageLookup}},
	"tool_input":      {{"tool_calls", "input_json", toolLookup}},
	"tool_result": {
		{"tool_calls", "result_content", toolLookup},
		{"tool_result_events", "content", toolLookup},
		{"image_text", "text", imageLookup},
	},
}

// contentLookups holds a content search's lookup for each kind of column. The
// zero value narrows nothing.
type contentLookups struct {
	text  string // message and thinking text, on the fold index
	image string // tool result image text, on the fold index, matched by case
	tool  string // tool input and output, on the lowercase index
}

func ordinaryLookup(l contentLookups) string { return l.text }
func imageLookup(l contentLookups) string    { return l.image }
func toolLookup(l contentLookups) string     { return l.tool }

// answers reports whether every column the sources read has a lookup.
func (l contentLookups) answers(sources []string) bool {
	for _, source := range sources {
		for _, c := range contentSearchColumns[source] {
			if c.lookup(l) == "" {
				return false
			}
		}
	}
	return true
}

// textIndex indexes every three-character piece of a lowercased column, which
// finds the rows that could hold any literal of three characters or more,
// whatever word boundaries it crosses. lowerUTF8 folds every character ILIKE
// folds; lower misses some on older servers.
func textIndex(name, column string) indexSpec {
	return indexSpec{name: name, expr: "lowerUTF8(" + column + ")", typ: "text(tokenizer = ngrams(3))"}
}

// foldedTextIndex indexes every three-character piece of an ordinary text
// column's fold.
func foldedTextIndex(name, column string) indexSpec {
	return indexSpec{name: name, expr: textfold.ClickHouse(column), typ: "text(tokenizer = ngrams(3))"}
}

// textIndexNames lists the text indexes a lookup relies on.
func textIndexNames() []string {
	var names []string
	for _, t := range mirrorTables {
		for _, i := range t.indexes {
			if strings.HasPrefix(i.typ, "text(") {
				names = append(names, i.name)
			}
		}
	}
	return names
}

// foldedLookup is textLookup for the fold indexes: it returns the condition
// that the fold of the %[1]s text could hold the fold of at least atLeast of
// literals, or "".
func foldedLookup(literals []string, atLeast int) string {
	var held []string
	for _, literal := range literals {
		literal = norm.NFC.String(literal)
		if !utf8.ValidString(literal) || min(utf8.RuneCountInString(literal),
			utf8.RuneCountInString(textmatch.Fold(literal))) < 3 {
			atLeast-- // Any row could hold it.
			continue
		}
		needle := textfold.ClickHouse(fmt.Sprintf("unhex('%x')", stringutil.TruncateRunes(literal, 64, "")))
		held = append(held, fmt.Sprintf("hasAllTokens(%s, ngrams(%s, 3))", textfold.ClickHouse("%[1]s"), needle))
	}
	return atLeastOf(held, atLeast)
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
	return atLeastOf(held, atLeast)
}

// atLeastOf is the condition that at least atLeast of held pass, or "".
func atLeastOf(held []string, atLeast int) string {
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

// searchSettings lets a search statement pass the default 256 KiB
// max_query_size: folded predicates spell out the fold for each term and
// column.
func searchSettings() chdriver.Settings {
	return chdriver.Settings{"max_query_size": 4 << 20}
}

// newestMatches returns the matches of f from f.Cursor up to one past f.Limit,
// in the order of a full scan: rows that pass exact, a textLookup, then messages
// holding every one of words, then one fewer, and so on, each list newest
// session first. search lists the matches of the filter it is given in the
// sessions its context allows. lookup narrows the rows it reads (couldHold);
// matched selects a ranked list, and is empty for rows holding the literals.
// When the text indexes cannot answer, search runs once over every session.
func newestMatches[T any](
	ctx context.Context, s *Store, f db.ContentSearchFilter, scopeWhere string, scopeArgs []any,
	exact contentLookups, words db.ContentWords,
	search func(ctx context.Context, f db.ContentSearchFilter, lookups contentLookups, matched string) ([]T, error),
) ([]T, error) {
	scanned := ""
	if len(words.Terms) > 0 {
		scanned = "n >= 1"
	}
	// A lookup misses matches in a table without the index, and costs more than
	// the scan in a part without it. These tables have only text indexes, and a
	// part gets them together (addSkipIndexes), so such a part stores no index
	// data.
	// A mirror from an older release has its own indexes until maintenance adds
	// the current ones, so the parts check alone does not show them missing.
	var unbuilt, defined uint64
	names := textIndexNames()
	placeholders, nameArgs := db.InPlaceholders(names)
	if err := s.queryRowContext(ctx, `SELECT (SELECT count() FROM system.parts
		WHERE database = currentDatabase() AND table IN ('messages', 'tool_calls', 'tool_result_events', 'image_text')
			AND active AND rows > 0 AND secondary_indices_compressed_bytes = 0 AND NOT startsWith(name, 'patch-')),
		(SELECT count() FROM system.data_skipping_indices
		WHERE database = currentDatabase() AND name IN `+placeholders+`)`,
		nameArgs...,
	).Scan(&unbuilt, &defined); err != nil {
		return nil, fmt.Errorf("checking clickhouse text indexes: %w", err)
	}
	// Each list is read from its start, so the page is cut from the whole. A
	// cursor so large that want overflows is left to the scan.
	first, want := f, f.Cursor+f.Limit+1
	first.Cursor, first.Limit = 0, want-1
	// A swapped join would hold the matched text in memory.
	settings := searchSettings()
	settings["query_plan_join_swap_table"] = "false"
	scan := chdriver.Context(ctx, chdriver.WithSettings(settings))
	if unbuilt > 0 || defined < uint64(len(names)) || want < 0 {
		return search(scan, f, contentLookups{}, scanned)
	}
	var matches []T
	for held := len(words.Terms) + 1; held > 0 && len(matches) < want; held-- {
		lookups, matched := exact, ""
		if held <= len(words.Terms) {
			first.Sources = []string{"messages"}
			lookups = contentLookups{text: foldedLookup(words.CandidatePrefixes(), held)}
			matched = fmt.Sprintf("tier = 1 AND n = %d", held)
		} else if f.Mode == "fts" && held > 1 {
			continue
		}
		sources := first.Sources
		if first.SearchToolOutput() {
			sources = append(slices.Clone(sources), toolOutputColumns)
		}
		if !lookups.answers(sources) {
			return search(scan, f, contentLookups{}, scanned)
		}
		ids, rows, err := s.contentCandidates(scan, sources, scopeWhere, scopeArgs, lookups)
		if err != nil {
			return nil, err
		}
		// ClickHouse applies this filter wherever a query names the table, and
		// reads the listed sessions by primary key.
		const listed = `'session_id IN ` + candidateSessions + `'`
		filters := chdriver.WithSettings(chdriver.Settings{
			"additional_table_filters":   "{'messages':" + listed + ",'tool_calls':" + listed + ",'tool_result_events':" + listed + "}",
			"query_plan_join_swap_table": settings["query_plan_join_swap_table"],
			"max_query_size":             settings["max_query_size"],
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
			list, err = search(chdriver.Context(ctx, chdriver.WithExternalTable(table), filters), first, lookups, matched)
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

// contentCandidates lists the sessions with rows that pass lookups, newest
// first, and the number of those rows in each.
func (s *Store) contentCandidates(
	ctx context.Context, sources []string, scopeWhere string, scopeArgs []any, lookups contentLookups,
) (ids []string, rows []int, err error) {
	var branches []string
	for _, source := range sources {
		for _, c := range contentSearchColumns[source] {
			branches = append(branches, "SELECT session_id FROM "+c.table+" WHERE "+fmt.Sprintf(c.lookup(lookups), c.column))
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
