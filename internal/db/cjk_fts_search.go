package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"

	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/textmatch"

	"go.kenn.io/agentsview/internal/searchtext"
	"go.kenn.io/agentsview/internal/stringutil"
)

type messageFTSQuery struct {
	table       string
	match       string
	plain       string
	snippetTerm string
	literals    []string
}

func (db *DB) prepareMessageFTSQuery(
	ctx context.Context, raw string,
) (messageFTSQuery, error) {
	return db.prepareMessageFTSQueryWithCJK(ctx, raw, containsCJK(raw) && db.HasCJKFTS(ctx))
}

func (db *DB) prepareMessageFTSQueryWithCJK(ctx context.Context, raw string, cjk bool) (messageFTSQuery, error) {
	trimmed := strings.TrimSpace(raw)
	typed := PrepareFTSQuery(trimmed)
	prepared := messageFTSFold(ctx, db.getReader().QueryRowContext)(typed)
	// plain and literals are matched against stored text, so they stay as typed.
	query := messageFTSQuery{
		table: "messages_fts",
		match: prepared,
		plain: StripFTSQuotes(typed),
	}
	if !cjk && db.searchIndexRepairPending.Load() && simpleFTSRuntimeConfig.available() && containsCJK(raw) {
		return messageFTSQuery{}, ErrSearchRebuilding
	}
	quotedWord := strings.Count(trimmed, `"`) == 2 && strings.HasSuffix(trimmed, `"`) && !strings.ContainsFunc(trimmed, unicode.IsSpace)
	if !cjk && lexical.ContainsUnspaced(trimmed) && (!strings.HasPrefix(trimmed, `"`) || quotedWord) {
		// unicode61 indexes an unspaced sentence as one token. Match each
		// literal within the same message when the character index is absent.
		query.literals = parseContentSearchTerms(query.plain, true)
		if len(query.literals) > 0 {
			query.snippetTerm = query.literals[0]
		}
	}
	if prepared == "" || !cjk {
		return query, nil
	}

	query.table = "messages_cjk_fts"
	if strings.HasPrefix(trimmed, `"`) {
		// A leading quote is the established opt-in for an explicit FTS5
		// expression. Preserve phrases, operators, and grouping verbatim.
		query.match = prepared
		return query, nil
	}
	if strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
	}) {
		// Jieba turns kana and Hangul queries into independent character
		// matches. Keep each whitespace-delimited term as a phrase in the
		// character index instead. Han-only queries remain Chinese-segmented;
		// callers can quote Japanese kanji phrases to preserve their order.
		return query, nil
	}

	conn, err := db.getReader().Conn(ctx)
	if err != nil {
		return messageFTSQuery{}, fmt.Errorf(
			"acquiring CJK FTS query connection: %w", err,
		)
	}
	defer conn.Close()

	simpleFTSJiebaMu.Lock()
	err = conn.QueryRowContext(
		ctx, "SELECT jieba_query(?, 0)", textmatch.Fold(trimmed),
	).Scan(&query.match)
	simpleFTSJiebaMu.Unlock()
	if err != nil {
		return messageFTSQuery{}, fmt.Errorf(
			"preparing CJK FTS query: %w", err,
		)
	}
	if strings.TrimSpace(query.match) == "" {
		return messageFTSQuery{}, &SearchInputError{
			Msg: "search: CJK FTS query is empty after tokenization",
		}
	}
	// jieba_query joins terms with AND and may add an unquoted prefix '*'.
	// Keep the first literal term to locate snippets when the raw query splits.
	firstTerm, _, _ := strings.Cut(query.match, " AND ")
	query.snippetTerm = StripFTSQuotes(strings.TrimSuffix(firstTerm, "*"))
	return query, nil
}

// messageFTSFold returns how to prepare a messages_fts query: as typed until a
// writable open has rebuilt the index with folded text.
func messageFTSFold(ctx context.Context, row func(context.Context, string, ...any) *sql.Row) func(string) string {
	return func(query string) string {
		var folded bool
		err := row(ctx,
			"SELECT EXISTS(SELECT 1 FROM stats WHERE key=? AND CAST(value AS INTEGER)>=CAST(? AS INTEGER))",
			searchCorpusVersionStatsKey, searchCorpusVersion,
		).Scan(&folded)
		if err != nil || !folded {
			return query
		}
		return searchtext.FoldFTSQuery(query)
	}
}

// messageFTSSpan returns how to locate the text a messages_fts highlight
// returns: a folded index returns folded text, an older one the text as stored,
// whose spellings only case folding may join.
func messageFTSSpan(fold func(string) string) func(string, string) (int, int, bool) {
	if fold("A") == "A" {
		return stringutil.CaseInsensitiveSpan
	}
	return searchtext.Span
}

// messageFTSPreviewSpan returns how to locate a full-text operand in a stored
// body. An older index tries the spelling as written first, then folding, which
// finds what SQLite matched through accents.
func messageFTSPreviewSpan(fold func(string) string) func(string, string) (int, int, bool) {
	if fold("A") != "A" {
		return searchtext.Span
	}
	return func(text, pattern string) (int, int, bool) {
		if start, end, ok := stringutil.CaseInsensitiveSpan(text, pattern); ok {
			return start, end, true
		}
		return searchtext.Span(text, pattern)
	}
}

// messageFTSTargets returns the folded first words of forms, or none for an older
// index, which tells apart spellings folding joins, so stemSpan places its previews.
func messageFTSTargets(fold func(string) string, forms [][]string) []string {
	if fold("A") == "A" {
		return nil
	}
	return searchtext.Targets(forms)
}

// cjkScripts routes text containing Han, Hangul, Hiragana, or Katakana to the
// CJK index. Only its script detection is used here; query preparation stays
// with the simple tokenizer's jieba_query.
var cjkScripts = lexical.EnableCharacterPhrase()

func containsCJK(text string) bool {
	return cjkScripts.IndexFor(text) == lexical.IndexCJK
}

func (q messageFTSQuery) literalWhere(column string) (string, []any) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	predicates := make([]string, 0, len(q.literals))
	for _, term := range q.literals {
		if uncasedUnspacedTerm(term) {
			// These scripts have no case variants. Keep the scan inside SQLite.
			predicates = append(predicates, "instr("+column+", "+b.Add(term)+") > 0")
		} else {
			predicates = append(predicates, searchtext.ContainsPredicate(b, column, term))
		}
	}
	return predicateTree(predicates, " AND "), b.Args()
}

// where matches the literal terms or, as before the fallback, the indexed words.
// words selects the row IDs of the latter and takes q.match.
func (q messageFTSQuery) where(column, id, words string) (string, []any) {
	literal, args := q.literalWhere(column)
	return "(" + literal + " OR " + id + " IN (" + words + "))", append(args, q.match)
}

func (q messageFTSQuery) trigramQuery() string {
	for _, term := range q.literals {
		if match, ok := termsIndexQuery(term); ok && uncasedUnspacedTerm(term) {
			return match
		}
	}
	return ""
}

func uncasedUnspacedTerm(term string) bool {
	return strings.IndexFunc(term, func(r rune) bool {
		return r != 'ー' && !lexical.ContainsUnspaced(string(r))
	}) < 0
}
