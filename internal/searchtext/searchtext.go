// Package searchtext applies textmatch's matching rule to FTS5 queries and to
// the text their snippets show.
package searchtext

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/textmatch"
)

// InlineImagePattern is shared by the SQLite, PostgreSQL and ClickHouse
// trigram indexes and their exact matches. Keep a separator between the
// surrounding words without changing the archived source.
const InlineImagePattern = `data:image/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=_-]{200,}`

var inlineImage = regexp.MustCompile("(?i)" + InlineImagePattern)

// WithoutInlineImages keeps text around large inline images searchable.
func WithoutInlineImages(text string) string {
	if len(text) < 200 || !strings.Contains(text, "64,") {
		return text
	}
	return inlineImage.ReplaceAllString(text, " ")
}

// PostgresText uses explicit casts to match pg_get_expr during index upgrades.
func PostgresText(column string) string {
	return "regexp_replace(" + column + ", '" + InlineImagePattern + "'::text, ' '::text, 'gi'::text)"
}

// ftsOperators matches quoted strings and FTS5's operators, which are
// recognized only in upper case.
var ftsOperators = regexp.MustCompile(`"(?:[^"]|"")*"|\b(?:AND|OR|NOT|NEAR)\b`)

// FoldFTSQuery folds an FTS5 query's operands to match a folded index.
func FoldFTSQuery(query string) string {
	var b strings.Builder
	rest := 0
	for _, span := range ftsOperators.FindAllStringIndex(query, -1) {
		b.WriteString(textmatch.Fold(query[rest:span[0]]))
		if token := query[span[0]:span[1]]; token[0] == '"' {
			b.WriteString(textmatch.Fold(token))
		} else {
			b.WriteString(token)
		}
		rest = span[1]
	}
	b.WriteString(textmatch.Fold(query[rest:]))
	return b.String()
}

// Span locates pattern under textmatch's rule and returns the byte range of the
// whole letters that matched.
func Span(text, pattern string) (int, int, bool) {
	start, end, _ := textmatch.Find(text, pattern, true)
	if start < 0 {
		return 0, 0, false
	}
	return start, end, true
}

// IsWordBreak splits text as stored, where an accent may be a mark of its own.
func IsWordBreak(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
}

// Targets returns the folded first word of every query form, for Words.
func Targets(forms [][]string) []string {
	var targets []string
	seen := make(map[string]struct{})
	for _, term := range forms {
		for _, form := range term {
			parts := strings.FieldsFunc(form, IsWordBreak)
			if len(parts) == 0 {
				continue
			}
			w := textmatch.Fold(parts[0])
			if _, ok := seen[w]; ok {
				continue
			}
			seen[w] = struct{}{}
			targets = append(targets, w)
		}
	}
	return targets
}

// Words yields the byte range of each word of body whose fold is one of targets.
func Words(body string, targets []string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		offset := 0
		for word := range strings.FieldsFuncSeq(body, IsWordBreak) {
			offset += strings.Index(body[offset:], word)
			if slices.Contains(targets, textmatch.Fold(word)) && !yield(offset, offset+len(word)) {
				return
			}
			offset += len(word)
		}
	}
}

// RebuildMessageFTSSQL fills a SQLite message index with folded text. FTS5's
// 'rebuild' would index the content view, which keeps the text snippets show.
func RebuildMessageFTSSQL(table string) string {
	return "INSERT INTO " + table + "(rowid, content, rendered) " +
		"SELECT id, agentsview_fold_text(content), agentsview_fold_text(rendered) FROM message_search_content"
}

// SQLiteBuilder is the part of db.QueryBuilder that ContainsPredicate needs.
type SQLiteBuilder interface {
	Add(v any) string
	ContainsPredicate(col, pattern string) string
}

// ContainsPredicate matches pattern in col under textmatch's rule, in SQLite
// connections that register agentsview_text_contains. Native LIKE already
// matches ASCII rows, so only other rows call Go.
func ContainsPredicate(b SQLiteBuilder, col, pattern string) string {
	folded := textmatch.Fold(pattern)
	contains := func() string {
		return "agentsview_text_contains(COALESCE(" + col + ", ''), " + b.Add(folded) + ")"
	}
	if strings.ContainsFunc(folded, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return contains()
	}
	like := b.ContainsPredicate(col, folded)
	return "(" + like + " OR (length(" + col + ") <> octet_length(" + col + ")" +
		" AND " + contains() + "))"
}

// Mark wraps every match of terms in body with before and after. It also
// returns the offset in the result of the mark that opens the passage best
// matching the query: the whole phrase, or else the most distinct terms within
// width bytes. It returns -1 when nothing matches. FTS5 matches other forms of
// a word, and a phrase across punctuation, so a term marks the text indexed
// returns for it, located by find. Terms mark where they occur only when that finds no match.
func Mark(body, phrase string, terms []string, indexed func(term int) []string, find func(text, pattern string) (int, int, bool), width int, before, after string) (string, int) {
	type hit struct{ start, end, term int }
	var hits []hit
	collect := func(find func(string, string) (int, int, bool), texts func(int) []string) {
		for i := range terms {
			for _, text := range texts(i) {
				spans, _ := termSpans(body, text, find)
				for _, span := range spans {
					hits = append(hits, hit{span[0], span[1], i})
				}
			}
		}
	}
	if collect(find, indexed); len(hits) == 0 {
		collect(Span, func(i int) []string { return []string{strings.TrimRight(terms[i], "*")} })
	}
	slices.SortFunc(hits, func(a, b hit) int { return cmp.Compare(a.start, b.start) })
	anchor := -1
	// The phrase anchors only where it begins and ends in marked text: "files"
	// also starts "fileserver", which the index doesn't match.
	spans, atWord := termSpans(body, phrase, Span)
	at := slices.IndexFunc(spans, func(span [2]int) bool {
		return slices.ContainsFunc(hits, func(h hit) bool { return h.start == span[0] }) &&
			slices.ContainsFunc(hits, func(h hit) bool { return h.start < span[1] && span[1] <= h.end })
	})
	if atWord && at >= 0 {
		anchor = spans[at][0]
	} else {
		most := 0
		for i, first := range hits {
			seen := map[int]struct{}{}
			for j := i; j < len(hits) && hits[j].end-first.start+(j-i+1)*len(before+after) <= width; j++ {
				seen[hits[j].term] = struct{}{}
			}
			if i == 0 || len(seen) > most {
				anchor, most = first.start, len(seen)
			}
		}
	}
	var out strings.Builder
	last, mark := 0, -1
	for i := 0; i < len(hits); {
		start, end := hits[i].start, hits[i].end
		for i++; i < len(hits) && hits[i].start <= end; i++ {
			end = max(end, hits[i].end)
		}
		out.WriteString(body[last:start])
		if start <= anchor && anchor < end {
			mark = out.Len()
		}
		out.WriteString(before + body[start:end] + after)
		last = end
	}
	out.WriteString(body[last:])
	return out.String(), mark
}

// termSpans returns the matches of term in body. FTS5 matches words, so it
// prefers whole words, then word starts, and reports whether it found either.
// Text written without spaces has neither, so any match counts there.
func termSpans(body, term string, find func(string, string) (int, int, bool)) ([][2]int, bool) {
	var whole, starts, all [][2]int
	for off := 0; off < len(body); {
		start, end, ok := find(body[off:], term)
		if !ok {
			break
		}
		span := [2]int{off + start, off + end}
		off = span[1]
		all = append(all, span)
		before, _ := utf8.DecodeLastRuneInString(body[:span[0]])
		after, _ := utf8.DecodeRuneInString(body[span[1]:])
		if span[0] == 0 || IsWordBreak(before) {
			starts = append(starts, span)
			if span[1] == len(body) || IsWordBreak(after) {
				whole = append(whole, span)
			}
		}
	}
	switch {
	case len(whole) > 0:
		return whole, true
	case len(starts) > 0:
		return starts, true
	}
	return all, false
}

// PorterMatcher returns a lookup of the text SQLite's word index matches
// in body for an operand, using before and after, which body must not contain,
// to read highlight(). It indexes body alone, on the first lookup: highlight()
// on messages_fts would apply the folded index's token positions to the stored
// text. A lookup is valid until another matcher of tx is used.
func PorterMatcher(ctx context.Context, tx *sql.Tx, fold func(string) string, body, before, after string) func(operand string) ([]string, error) {
	indexed := false
	return func(operand string) ([]string, error) {
		if !indexed {
			if err := indexSnippetBody(ctx, tx, fold(body)); err != nil {
				return nil, err
			}
			indexed = true
		}
		return porterMatches(ctx, tx, operand, before, after)
	}
}

func indexSnippetBody(ctx context.Context, tx *sql.Tx, body string) error {
	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS temp.snippet_fts
			USING fts5(content, rendered, tokenize='porter unicode61')`,
		`DELETE FROM snippet_fts`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("preparing snippet index: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO snippet_fts(content, rendered) VALUES(?1, ?1)`,
		body); err != nil {
		return fmt.Errorf("indexing snippet body: %w", err)
	}
	return nil
}

func porterMatches(ctx context.Context, tx *sql.Tx, operand, before, after string) ([]string, error) {
	var marked string
	// A column filter highlights only its own column, so read both.
	err := tx.QueryRowContext(ctx, `SELECT highlight(snippet_fts, 0, ?1, ?2) || highlight(snippet_fts, 1, ?1, ?2)
		FROM snippet_fts WHERE snippet_fts MATCH ?3`,
		before, after, operand).Scan(&marked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("matching snippet body: %w", err)
	}
	var matches []string
	for _, part := range strings.Split(marked, before)[1:] {
		if text, _, ok := strings.Cut(part, after); ok && !slices.Contains(matches, text) {
			matches = append(matches, text)
		}
	}
	return matches, nil
}
