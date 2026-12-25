// Package searchtext applies textmatch's matching rule to FTS5 queries and to
// the text their snippets show.
package searchtext

import (
	"cmp"
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/textmatch"
)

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

// RecallEntriesBackfill and RecallEvidenceBackfill fill SQLite's recall
// indexes with folded text.
const (
	RecallEntriesBackfill = `INSERT INTO recall_entries_fts(rowid, title, body, trigger)
	SELECT rowid, agentsview_fold_text(title), agentsview_fold_text(body),
		agentsview_fold_text(trigger) FROM recall_entries`
	RecallEvidenceBackfill = `INSERT INTO recall_evidence_fts(rowid, snippet)
	SELECT id, agentsview_fold_text(snippet) FROM recall_evidence`
)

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

// Mark wraps every match of terms in body with before and after. FTS5 also
// matches other forms of a word, and a phrase across punctuation, so a term
// found nowhere marks the words forms returns for it.
func Mark(body string, terms []string, forms func(string) []string, before, after string) string {
	var spans [][2]int
	for _, term := range terms {
		term = strings.TrimRight(term, "*")
		found := termSpans(body, term)
		if len(found) == 0 {
			for start, end := range Words(body, forms(term)) {
				found = append(found, [2]int{start, end})
			}
		}
		spans = append(spans, found...)
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	var out strings.Builder
	last := 0
	for i := 0; i < len(spans); {
		start, end := spans[i][0], spans[i][1]
		for i++; i < len(spans) && spans[i][0] <= end; i++ {
			end = max(end, spans[i][1])
		}
		out.WriteString(body[last:start])
		out.WriteString(before + body[start:end] + after)
		last = end
	}
	out.WriteString(body[last:])
	return out.String()
}

// termSpans returns the matches of term in body. FTS5 matches words, so it
// prefers whole words, then word starts. Text written without spaces has
// neither, so any match counts there.
func termSpans(body, term string) [][2]int {
	var whole, starts, all [][2]int
	for off := 0; off < len(body); {
		start, end, ok := Span(body[off:], term)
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
		return whole
	case len(starts) > 0:
		return starts
	}
	return all
}
