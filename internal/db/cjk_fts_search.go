package db

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/textmatch"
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
	prepared := db.messageFTSFold(ctx)(PrepareFTSQuery(trimmed))
	query := messageFTSQuery{
		table: "messages_fts",
		match: prepared,
		plain: StripFTSQuotes(prepared),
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
		ctx, "SELECT jieba_query(?, 0)", foldFTSQuery(trimmed),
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

// ftsOperators matches quoted strings and FTS5's operators, which are
// recognized only in upper case.
var ftsOperators = regexp.MustCompile(`"(?:[^"]|"")*"|\b(?:AND|OR|NOT|NEAR)\b`)

// messageFTSFold returns how to prepare a messages_fts query: as typed until a
// writable open has rebuilt the index with folded text.
func (db *DB) messageFTSFold(ctx context.Context) func(string) string {
	return func(query string) string {
		var folded bool
		err := db.getReader().QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM stats WHERE key=? AND CAST(value AS INTEGER)>=CAST(? AS INTEGER))",
			searchCorpusVersionStatsKey, searchCorpusVersion,
		).Scan(&folded)
		if err != nil || !folded {
			return query
		}
		return foldFTSQuery(query)
	}
}

// foldFTSQuery folds an FTS5 query's operands to match the folded index.
func foldFTSQuery(query string) string {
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
		predicates = append(predicates, b.ContainsPredicate(column, term))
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
		if match, ok := substringIndexQuery(textmatch.Fold(term)); ok {
			return match
		}
	}
	return ""
}
