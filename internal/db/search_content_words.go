package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/unicode/norm"
)

// contentWords is a natural-language query: the words a message can hold,
// counted per message, and the quoted phrases it must contain.
type contentWords struct {
	terms   []string   // one FTS expression per word, or the literal words for CJK
	literal bool       // require every term as a substring in one message
	phrases []string   // quoted phrases checked against the message's own words
	match   string     // FTS expression requiring word-bearing phrases
	forms   [][]string // each word's regular forms, for the other backends
}

func (q contentWords) wordCount() int {
	if !q.literal {
		return len(q.terms)
	}
	// A quoted phrase matches as one literal but contributes each distinct word.
	return len(ParseContentSearchTerms(strings.Join(q.terms, " ")))
}

// ContentWords is a natural query for backends without FTS5: each word's
// regular forms and the quoted phrases a match must hold.
type ContentWords struct {
	Terms   [][][]string
	Phrases []string
}

// WordSnippetRange finds the exact pattern or the first whole word matching a
// query form, falling back to the start of body.
func WordSnippetRange(body, pattern string, words ContentWords) (int, int) {
	if start, end, ok := TextSpan(body, pattern); ok {
		return start, end
	}
	offset := 0
	for word := range strings.FieldsFuncSeq(body, isWordBreak) {
		offset += strings.Index(body[offset:], word)
		folded := textmatch.Fold(word)
		for _, term := range words.Terms {
			// A form spanning punctuation centers on its first word, as
			// ftsTermSpan does for phrases matched across punctuation.
			if slices.ContainsFunc(term[0], func(form string) bool {
				parts := strings.FieldsFunc(form, isWordBreak)
				return len(parts) > 0 && folded == textmatch.Fold(parts[0])
			}) {
				return offset, offset + len(word)
			}
		}
		offset += len(word)
	}
	return 0, 0
}

// RouteContentWords applies SQLite's gates for word matching to f, a
// substring or fts search. It returns f with a fully quoted pattern unquoted.
func RouteContentWords(f ContentSearchFilter) (ContentSearchFilter, ContentWords, bool) {
	if f.Mode == "fts" && (hasFTSPrefix(f.Pattern) || strings.HasPrefix(strings.TrimSpace(f.Pattern), `NOT "`)) {
		return f, ContentWords{}, false
	}
	f, q, ok := routeContentWords(f, false, foldFTSQuery)
	return f, ContentWords{Terms: mirrorWordForms(q.forms), Phrases: q.phrases}, ok
}

func mirrorWordForms(terms [][]string) [][][]string {
	result := make([][][]string, 0, len(terms))
	for _, forms := range terms {
		parts := strings.FieldsFunc(forms[0], isSeparator)
		if len(parts) < 2 {
			result = append(result, [][]string{forms})
			continue
		}
		var term [][]string
		for _, part := range parts {
			natural, err := literalFTSAnalyzer.PrepareNatural(part)
			if err != nil || len(natural.CountTerms) == 0 {
				term = append(term, []string{part})
			} else {
				term = append(term, natural.CountTerms[0].Forms)
			}
		}
		result = append(result, term)
	}
	return result
}

func hasFTSPrefix(pattern string) bool {
	quoted := false
	for _, r := range pattern {
		if r == '"' {
			quoted = !quoted
		} else if r == '*' && !quoted {
			return true
		}
	}
	return false
}

func routeContentWords(f ContentSearchFilter, allowLiteral bool, fold func(string) string) (ContentSearchFilter, contentWords, bool) {
	words := f.Mode == "fts" && !explicitFTSExpression(f.Pattern)
	if f.Mode != "fts" {
		var quoted bool
		f.Pattern, quoted = unquoteContentSearch(f.Pattern)
		words = !quoted && hasSource(f, "messages") && len(strings.Fields(f.Pattern)) > 1
		if words && allowLiteral && containsCJK(f.Pattern) {
			return f, contentWords{terms: cjkContentTerms(f.Pattern), literal: true}, true
		}
	}
	if !words {
		return f, contentWords{}, false
	}
	q, ok := contentWordsQuery(f.Pattern, fold)
	return f, q, ok
}

// contentWordsQuery prepares pattern for ranked word search. It reports false
// when the pattern has no word FTS can count, or when it needs the CJK index,
// whose segmentation the word count does not model.
func contentWordsQuery(pattern string, fold func(string) string) (contentWords, bool) {
	if containsCJK(pattern) {
		return contentWords{}, false
	}
	natural, err := literalFTSAnalyzer.PrepareNatural(norm.NFC.String(pattern))
	var q contentWords
	if err != nil || len(natural.CountTerms) == 0 {
		return contentWords{}, false
	}
	if len(natural.Phrases) > 0 {
		q.match = fold(natural.Match)
		q.phrases = append(q.phrases, natural.Phrases...)
	}
	for _, term := range natural.CountTerms {
		q.terms = append(q.terms, fold(term.Match))
		q.forms = append(q.forms, term.Forms)
	}
	return q, true
}

// snippetTerm is an FTS expression whose operands locate any query word.
func (q contentWords) snippetTerm() string { return strings.Join(q.terms, " OR ") }

// phraseMatch reports whether body holds the words of phrase adjacent and in
// order under textmatch's rule, with only punctuation or space between them.
func phraseMatch(body, phrase string) bool {
	want := strings.FieldsFunc(textmatch.Fold(phrase), isSeparator)
	have := strings.FieldsFunc(textmatch.Fold(body), isSeparator)
	for i := 0; i+len(want) <= len(have); i++ {
		if slices.Equal(have[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

func isSeparator(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }

// isWordBreak splits text as stored, where an accent may be a mark of its own.
func isWordBreak(r rune) bool { return isSeparator(r) && !unicode.IsMark(r) }

// unquoteContentSearch returns the text inside a single fully quoted query.
func unquoteContentSearch(pattern string) (string, bool) {
	trimmed := strings.TrimSpace(pattern)
	if strings.HasPrefix(trimmed, "«") || strings.HasPrefix(trimmed, "”") {
		trimmed = stringutil.LeadingPhraseQuotes(trimmed)
	}
	runes := []rune(trimmed)
	if len(runes) < 2 {
		return pattern, false
	}
	inner := string(runes[1 : len(runes)-1])
	ascii := runes[0] == '"' && runes[len(runes)-1] == '"' && !strings.ContainsRune(inner, '"')
	curly := (runes[0] == '“' || runes[0] == '„') && (runes[len(runes)-1] == '”' || runes[len(runes)-1] == '“') && !strings.ContainsAny(inner, `“”„`)
	if (ascii || curly) && strings.TrimSpace(inner) != "" {
		return inner, true
	}
	return pattern, false
}

// explicitFTSExpression reports whether a leading-quote pattern uses FTS5 syntax.
func explicitFTSExpression(pattern string) bool {
	if !strings.HasPrefix(strings.TrimSpace(pattern), `"`) {
		return false
	}
	tokens, err := ftsTokens(pattern)
	if err != nil {
		return true // FTS5 reports malformed expressions
	}
	natural := false
	for _, token := range tokens {
		if token.kind != "term" {
			return true
		}
		if strings.HasPrefix(token.raw, `"`) {
			if strings.HasSuffix(token.raw, "*") {
				return true
			}
		} else if token.text == "NEAR" || strings.ContainsAny(token.raw, "*+:^") {
			return true
		} else {
			natural = true
		}
	}
	return !natural
}

// Package variables so serial unit tests can exercise tier and batch
// boundaries on small fixtures. Tests overriding them must not call
// t.Parallel().
var (
	// wordRareProbeLimit is the maximum global FTS hit count for a term,
	// quoted phrase, or AND-expression to be materialized up front.
	wordRareProbeLimit = 1024
	// wordStreamMaxPostings bounds the random message reads for a scoped stream.
	wordStreamMaxPostings = 12_000
	// wordStreamVerifyBatch is the fewest ranked candidates a stream verifies
	// per query, extended to the end of a score tie.
	wordStreamVerifyBatch = 512
	// wordWalkFirstBatch bounds the initial session-batch message count during
	// newest-first word ranking in substring mode.
	wordWalkFirstBatch = 1024
	// wordScopedIndexMaxMessages caps covering-index materialization of all
	// scoped message IDs for BM25-ranked (fts/hybrid) queries.
	wordScopedIndexMaxMessages int64 = 250_000
)

const (
	wordWalkMaxBatch = 65536
	wordIntervalGap  = 65536
)

type rowidInterval struct {
	lo, hi int64
}

type wordCandidate struct {
	id          int64
	sessionRank int
	ordinal     int
	n           int
	rank        float64
}

// contentWordFilter limits word ranking. sessionsWhere selects sessions on the
// sessions table; where filters the message m and its session s, and may read
// message content.
type contentWordFilter struct {
	sessionsWhere string
	sessionsArgs  []any
	where         string
	args          []any
}

func (f contentWordFilter) fullWhere(q contentWords) (string, []any) {
	where := f.where + strings.Repeat(` AND agentsview_phrase_match(COALESCE(m.dialogue_text, m.content), ?)`, len(q.phrases))
	args := make([]any, 0, len(f.args)+len(q.phrases))
	args = append(args, f.args...)
	for _, phrase := range q.phrases {
		args = append(args, phrase)
	}
	return where, args
}

// mergeIntervals sorts intervals by lo and merges overlapping or adjacent ones
// whose gap is at most maxGap.
func mergeIntervals(ivs []rowidInterval, maxGap int64) []rowidInterval {
	if len(ivs) == 0 {
		return nil
	}
	slices.SortFunc(ivs, func(a, b rowidInterval) int {
		if c := cmp.Compare(a.lo, b.lo); c != 0 {
			return c
		}
		return cmp.Compare(a.hi, b.hi)
	})
	out := make([]rowidInterval, 0, min(len(ivs), 16))
	cur := ivs[0]
	for _, iv := range ivs[1:] {
		if iv.lo <= cur.hi+maxGap {
			if iv.hi > cur.hi {
				cur.hi = iv.hi
			}
			continue
		}
		out = append(out, cur)
		cur = iv
	}
	return append(out, cur)
}

// ftsProbeMatch reads up to limit rowids matching match in a messages_fts column
// in one row across CGO. complete is true when every matching rowid in the archive
// fit within limit.
func ftsProbeMatch(
	ctx context.Context, tx *sql.Tx, column, match string, limit int,
) ([]int64, bool, error) {
	var payload sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT CASE WHEN count(*) > ? THEN NULL ELSE json_group_array(rowid) END
		FROM (SELECT f.rowid AS rowid FROM messages_fts f WHERE f.`+column+` MATCH ? LIMIT ?)`,
		limit, match, limit+1,
	).Scan(&payload); err != nil {
		return nil, false, fmt.Errorf("probing word matches: %w", err)
	}
	if !payload.Valid {
		return nil, false, nil
	}
	var ids []int64
	if err := json.Unmarshal([]byte(payload.String), &ids); err != nil {
		return nil, false, fmt.Errorf("decoding word probe: %w", err)
	}
	return ids, true, nil
}

// addTermCountsForCandidates adds the number of matching expressions in terms
// (from messages_fts) to each candidate's n field. scoped must be sorted
// ascending by id. When phraseMatch is non-empty, candidates not matching it
// are dropped first.
func addTermCountsForCandidates(
	ctx context.Context, tx *sql.Tx, scoped []wordCandidate,
	phraseMatch string, terms []string,
) ([]wordCandidate, error) {
	if len(scoped) == 0 || (phraseMatch == "" && len(terms) == 0) {
		return scoped, nil
	}
	for _, stmt := range []string{
		`CREATE TEMP TABLE IF NOT EXISTS content_word_rare_probe (id INTEGER PRIMARY KEY)`,
		`DELETE FROM content_word_rare_probe`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return nil, fmt.Errorf("preparing rare probe: %w", err)
		}
	}
	ids := make([]int64, len(scoped))
	for i, c := range scoped {
		ids[i] = c.id
	}
	idsJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO content_word_rare_probe(id) SELECT value FROM json_each(?)`, string(idsJSON)); err != nil {
		return nil, fmt.Errorf("inserting rare probe ids: %w", err)
	}

	minID, maxID := scoped[0].id, scoped[len(scoped)-1].id
	if phraseMatch != "" {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM content_word_rare_probe WHERE id NOT IN (
				SELECT f.rowid FROM messages_fts f
				CROSS JOIN content_word_rare_probe r ON r.id = f.rowid
				WHERE f.content MATCH ? AND f.rowid BETWEEN ? AND ?
			)`, phraseMatch, minID, maxID,
		); err != nil {
			return nil, fmt.Errorf("filtering rare phrase matches: %w", err)
		}
		matched, err := queryIDSet(ctx, tx, `SELECT id FROM content_word_rare_probe`)
		if err != nil {
			return nil, fmt.Errorf("reading rare phrase matches: %w", err)
		}
		if len(matched) == 0 {
			return nil, nil
		}
		kept := scoped[:0]
		for _, c := range scoped {
			if _, ok := matched[c.id]; ok {
				kept = append(kept, c)
			}
		}
		if len(kept) == 0 {
			return nil, nil
		}
		scoped = kept
		minID, maxID = scoped[0].id, scoped[len(scoped)-1].id
	}
	if len(terms) == 0 {
		return scoped, nil
	}
	byID := make(map[int64]int, len(scoped))
	for i, c := range scoped {
		byID[c.id] = i
	}
	termsJSON, err := json.Marshal(terms)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT f.rowid, count(*)
		FROM json_each(?) t
		CROSS JOIN messages_fts f ON f.content MATCH t.value AND f.rowid BETWEEN ? AND ?
		CROSS JOIN content_word_rare_probe r ON r.id = f.rowid
		GROUP BY f.rowid`,
		string(termsJSON), minID, maxID,
	)
	if err != nil {
		return nil, fmt.Errorf("counting candidate word matches: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var extra int
		if err := rows.Scan(&id, &extra); err != nil {
			return nil, err
		}
		if pos, ok := byID[id]; ok {
			scoped[pos].n += extra
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return scoped, nil
}

func queryIDSet(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[int64]struct{}, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// listWordScopeSessions lists sessions in filter's scope in the order
// listScopeSessions gives, along with the summed message count.
func listWordScopeSessions(ctx context.Context, tx *sql.Tx, filter contentWordFilter, sessionID string, capMessages int64) ([]contentSession, int64, bool, error) {
	sessions, complete, err := listScopeSessions(ctx, tx, filter.sessionsWhere, filter.sessionsArgs, sessionID, capMessages)
	if err != nil {
		return nil, 0, false, err
	}
	var totalMessages int64
	for _, s := range sessions {
		totalMessages += int64(max(s.messages, 0))
	}
	return sessions, totalMessages, complete, nil
}

// populateBatchTemp fills temp table content_word_batch from the covering
// index idx_messages_session_ordinal and computes merged rowid intervals in
// content_word_intervals without crossing CGO per message row. A negative
// maxGap loads the ids and skips the intervals.
func populateBatchTemp(
	ctx context.Context, tx *sql.Tx, sessionIDs []string, baseRank int,
	hasEmitted bool, maxGap int64,
) (bool, error) {
	for _, stmt := range []string{
		`CREATE TEMP TABLE IF NOT EXISTS content_word_batch (
			id INTEGER PRIMARY KEY, session_rank INTEGER NOT NULL, ordinal INTEGER NOT NULL)`,
		`CREATE TEMP TABLE IF NOT EXISTS content_word_intervals (
			lo INTEGER NOT NULL, hi INTEGER NOT NULL)`,
		`DELETE FROM content_word_batch`,
		`DELETE FROM content_word_intervals`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return false, fmt.Errorf("preparing word batch: %w", err)
		}
	}
	list, err := json.Marshal(sessionIDs)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO content_word_batch(id, session_rank, ordinal)
		SELECT m.id, ? + s.key, m.ordinal
		FROM json_each(?) s
		CROSS JOIN messages m ON m.session_id = s.value`,
		baseRank, string(list),
	)
	if err != nil {
		return false, fmt.Errorf("loading scoped message ids: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if hasEmitted {
		if _, err := tx.ExecContext(ctx, `DELETE FROM content_word_batch WHERE id IN (SELECT id FROM content_word_emitted)`); err != nil {
			return false, fmt.Errorf("excluding emitted word matches: %w", err)
		}
	}
	if maxGap < 0 {
		return true, nil
	}
	return writeBatchIntervals(ctx, tx, maxGap)
}

func writeBatchIntervals(ctx context.Context, tx *sql.Tx, maxGap int64) (bool, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM content_word_intervals`); err != nil {
		return false, fmt.Errorf("clearing word intervals: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT min(id), max(id) FROM content_word_batch GROUP BY session_rank`)
	if err != nil {
		return false, fmt.Errorf("computing word intervals: %w", err)
	}
	defer rows.Close()
	var raw []rowidInterval
	for rows.Next() {
		var iv rowidInterval
		if err := rows.Scan(&iv.lo, &iv.hi); err != nil {
			return false, fmt.Errorf("scanning word interval: %w", err)
		}
		raw = append(raw, iv)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("reading word intervals: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("closing word intervals: %w", err)
	}
	if len(raw) == 0 {
		return false, nil
	}
	merged := mergeIntervals(raw, maxGap)
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO content_word_intervals(lo, hi) VALUES (?, ?)`)
	if err != nil {
		return false, fmt.Errorf("preparing word intervals: %w", err)
	}
	defer stmt.Close()
	for _, iv := range merged {
		if _, err := stmt.ExecContext(ctx, iv.lo, iv.hi); err != nil {
			return false, fmt.Errorf("inserting word interval: %w", err)
		}
	}
	return true, nil
}

// lookupCandidateMeta resolves (session_id, ordinal) for a small slice of
// message rowids and keeps only those belonging to sessionRank.
func lookupCandidateMeta(ctx context.Context, tx *sql.Tx, ids []int64, sessionRank map[string]int) ([]wordCandidate, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT m.id, m.session_id, m.ordinal
		FROM json_each(?) j
		CROSS JOIN messages m ON m.id = j.value`,
		string(list),
	)
	if err != nil {
		return nil, fmt.Errorf("scoping word matches: %w", err)
	}
	defer rows.Close()
	out := make([]wordCandidate, 0, len(ids))
	for rows.Next() {
		var id int64
		var sid string
		var ord int
		if err := rows.Scan(&id, &sid, &ord); err != nil {
			return nil, fmt.Errorf("scanning scoped word match: %w", err)
		}
		rank, ok := sessionRank[sid]
		if !ok {
			continue
		}
		out = append(out, wordCandidate{id: id, sessionRank: rank, ordinal: ord})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading scoped word matches: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing scoped word matches: %w", err)
	}
	return out, nil
}

// verifyWordCandidates filters a small slice of cands through where in order.
// When limit > 0, it checks adaptive chunks and stops as soon as limit pass.
func verifyWordCandidates(
	ctx context.Context, tx *sql.Tx, cands []wordCandidate,
	where string, whereArgs []any, limit int,
) ([]wordCandidate, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	stmt, err := tx.PrepareContext(ctx,
		`SELECT m.id, m.ordinal FROM json_each(?) j
		CROSS JOIN messages m ON m.id = j.value
		CROSS JOIN sessions s ON s.id = m.session_id
		WHERE `+where,
	)
	if err != nil {
		return nil, fmt.Errorf("preparing word filter: %w", err)
	}
	defer stmt.Close()

	var out []wordCandidate
	args := make([]any, 1+len(whereArgs))
	copy(args[1:], whereArgs)

	chunkSize := 512
	if limit > 0 {
		chunkSize = max(min(limit*2, 256), 32)
	}
	for start := 0; start < len(cands); {
		end := min(start+chunkSize, len(cands))
		chunk := cands[start:end]
		start = end

		ids := make([]int64, len(chunk))
		for i, c := range chunk {
			ids[i] = c.id
		}
		list, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		args[0] = string(list)
		passed, err := queryStmtIDSet(ctx, stmt, args, len(chunk))
		if err != nil {
			return nil, err
		}
		for _, c := range chunk {
			if ordinal, ok := passed[c.id]; ok {
				c.ordinal = ordinal
				out = append(out, c)
				if limit > 0 && len(out) >= limit {
					return out, nil
				}
			}
		}
		if limit > 0 && chunkSize < 512 {
			chunkSize = min(chunkSize*2, 512)
		}
	}
	return out, nil
}

func queryStmtIDSet(ctx context.Context, stmt *sql.Stmt, args []any, hint int) (map[int64]int, error) {
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("filtering word matches: %w", err)
	}
	defer rows.Close()
	passed := make(map[int64]int, hint)
	for rows.Next() {
		var id int64
		var ordinal int
		if err := rows.Scan(&id, &ordinal); err != nil {
			return nil, fmt.Errorf("scanning filtered word match: %w", err)
		}
		passed[id] = ordinal
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading filtered word matches: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing filtered word matches: %w", err)
	}
	return passed, nil
}

func compareRecencyCandidate(a, b wordCandidate) int {
	if c := cmp.Compare(a.sessionRank, b.sessionRank); c != 0 {
		return c
	}
	if c := cmp.Compare(a.ordinal, b.ordinal); c != 0 {
		return c
	}
	return cmp.Compare(a.id, b.id)
}

type probedWordTerms struct {
	rareHits   [][]int64 // complete sorted global rowids for rare terms; nil for common terms
	commonIdxs []int     // indices into q.terms of common terms
}

// probeWordTerms classifies each term in q.terms as rare (<= wordRareProbeLimit
// global FTS hits, fetched in full) or common (> wordRareProbeLimit).
func probeWordTerms(ctx context.Context, tx *sql.Tx, q contentWords) (probedWordTerms, error) {
	out := probedWordTerms{
		rareHits: make([][]int64, len(q.terms)),
	}
	for i, term := range q.terms {
		hits, complete, err := ftsProbeMatch(ctx, tx, "content", term, wordRareProbeLimit)
		if err != nil {
			return probedWordTerms{}, err
		}
		if complete {
			out.rareHits[i] = hits
		} else {
			out.commonIdxs = append(out.commonIdxs, i)
		}
	}
	return out, nil
}

// scoreRareUnion computes exact matched-word counts for every in-scope message
// that holds at least one rare term (and q.match when present).
func scoreRareUnion(
	ctx context.Context, tx *sql.Tx, q contentWords, probed probedWordTerms,
	sessionRank map[string]int,
) ([]wordCandidate, error) {
	rareCounts := make(map[int64]int)
	for _, hits := range probed.rareHits {
		for _, id := range hits {
			rareCounts[id]++
		}
	}
	if len(rareCounts) == 0 {
		return nil, nil
	}
	allIDs := make([]int64, 0, len(rareCounts))
	for id := range rareCounts {
		allIDs = append(allIDs, id)
	}
	slices.Sort(allIDs)
	scoped, err := lookupCandidateMeta(ctx, tx, allIDs, sessionRank)
	if err != nil {
		return nil, err
	}
	if len(scoped) == 0 {
		return nil, nil
	}
	slices.SortFunc(scoped, func(a, b wordCandidate) int { return cmp.Compare(a.id, b.id) })
	for i, c := range scoped {
		scoped[i].n = rareCounts[c.id]
	}
	commonTerms := make([]string, len(probed.commonIdxs))
	for i, idx := range probed.commonIdxs {
		commonTerms[i] = q.terms[idx]
	}
	return addTermCountsForCandidates(ctx, tx, scoped, q.match, commonTerms)
}

// buildContentWordHits fills a temporary table with every message that holds
// a query word and the number of words it holds. A query with quoted phrases
// keeps only the messages FTS finds holding every phrase. Used only as a
// fallback for unscoped BM25-ranked queries whose top tiers do not fill the
// page.
func buildContentWordHits(ctx context.Context, tx *sql.Tx, q contentWords) error {
	terms, err := json.Marshal(q.terms)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS content_word_hits (
		id INTEGER PRIMARY KEY, n INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("collecting word matches: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM content_word_hits`); err != nil {
		return fmt.Errorf("collecting word matches: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO content_word_hits
		SELECT f.rowid, count(*) FROM json_each(?) t
		CROSS JOIN messages_fts f WHERE f.content MATCH t.value GROUP BY f.rowid`, string(terms)); err != nil {
		return fmt.Errorf("collecting word matches: %w", err)
	}
	if q.match == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM content_word_hits WHERE id NOT IN (
		SELECT rowid FROM messages_fts WHERE messages_fts.content MATCH ?)`, q.match); err != nil {
		return fmt.Errorf("collecting phrase matches: %w", err)
	}
	return nil
}

// selectContentWordPage reads need messages after offset, ordered by how many
// query words they hold.
func selectContentWordPage(ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords, filter contentWordFilter, offset, need int) ([]ContentMatch, error) {
	if need <= 0 {
		return nil, nil
	}
	ranked := f.Mode == "fts" || f.Mode == "hybrid"
	eligible := ranked && q.match == "" && len(q.phrases) == 0 && f.SessionID == "" && len(q.terms) >= 1 && len(q.terms) <= 2
	where, whereArgs := filter.fullWhere(q)
	scopedProbe := eligible && f.Mode == "fts" && len(q.terms) == 1 && (ContentSearchHasSessionScope(f, SQLiteQueryDialect()) || len(NormalizeExcludeSessionIDs(f.ExcludeSessionIDs)) > 0)
	var capMessages int64
	if eligible {
		capMessages = wordScopedIndexMaxMessages
	}
	if scopedProbe {
		capMessages = int64(wordStreamMaxPostings)
	}
	sessions, scopeMessages, complete, err := listWordScopeSessions(ctx, tx, filter, f.SessionID, capMessages)
	if err != nil {
		return nil, err
	}
	smallScope := scopedProbe && complete && capMessages > 0
	if scopedProbe && !complete {
		_, postingsComplete, err := ftsProbeMatch(ctx, tx, "content", q.terms[0], wordStreamMaxPostings)
		if err != nil {
			return nil, err
		}
		if postingsComplete {
			return streamRankedWordPage(ctx, tx, f, q, filter, where, whereArgs, offset, need)
		}
		sessions, scopeMessages, complete, err = listWordScopeSessions(ctx, tx, filter, f.SessionID, wordScopedIndexMaxMessages)
		if err != nil {
			return nil, err
		}
	}
	if len(sessions) == 0 {
		return nil, nil
	}
	if eligible {
		var totalArchiveMessages int64
		_ = tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM stats WHERE key = 'message_count'`).Scan(&totalArchiveMessages)
		if !complete || (!smallScope && totalArchiveMessages != 0 && scopeMessages*2 > totalArchiveMessages) {
			return streamRankedWordPage(ctx, tx, f, q, filter, where, whereArgs, offset, need)
		}
	}
	sessionRank := make(map[string]int, len(sessions))
	for i, s := range sessions {
		sessionRank[s.id] = i
	}

	// Fast path when a required quoted phrase is globally rare: its matching
	// rowids are already a complete superset of every valid result.
	if q.match != "" {
		phraseIDs, complete, err := ftsProbeMatch(ctx, tx, "content", q.match, wordRareProbeLimit)
		if err != nil {
			return nil, err
		}
		if complete {
			return selectWordPageFromExactSet(ctx, tx, f, q, phraseIDs, sessionRank, where, whereArgs, offset, need, ranked)
		}
	}

	if !ranked {
		return selectRecencyWordPage(ctx, tx, f, q, sessions, sessionRank, where, whereArgs, offset, need)
	}
	return selectRankedWordPage(ctx, tx, f, q, sessions, sessionRank, scopeMessages, where, whereArgs, offset, need)
}

// streamRankedWordPage verifies rank ties before choosing the requested page.
func streamRankedWordPage(ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords, filter contentWordFilter, where string, args []any, offset, need int) ([]ContentMatch, error) {
	where += ` AND EXISTS (SELECT 1 FROM sessions WHERE id = m.session_id AND ` + filter.sessionsWhere + `)`
	args = append(append([]any{}, args...), filter.sessionsArgs...)
	want := offset + need
	match := q.terms[0]
	if len(q.terms) == 2 {
		match = strings.Join(q.terms, " AND ")
	}
	picked, err := streamRankedCandidates(ctx, tx, f.Mode, match, where, args, len(q.terms), want, nil)
	if err != nil {
		return nil, err
	}
	if len(q.terms) == 2 && len(picked) < want {
		skip := make(map[int64]struct{}, len(picked))
		for _, c := range picked {
			skip[c.id] = struct{}{}
		}
		more, err := streamRankedCandidates(ctx, tx, f.Mode, q.snippetTerm(), where, args, 1, want-len(picked), skip)
		if err != nil {
			return nil, err
		}
		picked = append(picked, more...)
	}
	if offset >= len(picked) {
		return nil, nil
	}
	return hydrateContentWordPage(ctx, tx, f, q, picked[offset:min(len(picked), want)])
}

func streamRankedCandidates(ctx context.Context, tx *sql.Tx, mode, match, where string, args []any, n, want int, skip map[int64]struct{}) ([]wordCandidate, error) {
	order := ` ORDER BY rank`
	if mode == "hybrid" {
		order += `, rowid`
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, rank FROM messages_fts WHERE content MATCH ?`+order, match)
	if err != nil {
		return nil, fmt.Errorf("ranking word matches: %w", err)
	}
	defer rows.Close()
	var picked, group []wordCandidate
	consume := func() error {
		limit := 0
		if mode == "hybrid" {
			limit = want - len(picked)
		}
		verified, err := verifyWordCandidates(ctx, tx, group, where, args, limit)
		if err != nil {
			return err
		}
		if mode != "hybrid" {
			slices.SortFunc(verified, func(a, b wordCandidate) int {
				if n := cmp.Compare(a.rank, b.rank); n != 0 {
					return n
				}
				if n := cmp.Compare(a.ordinal, b.ordinal); n != 0 {
					return n
				}
				return cmp.Compare(a.id, b.id)
			})
		}
		picked = append(picked, verified...)
		return nil
	}
	for rows.Next() {
		var c wordCandidate
		if err := rows.Scan(&c.id, &c.rank); err != nil {
			return nil, fmt.Errorf("scanning ranked word match: %w", err)
		}
		if _, ok := skip[c.id]; ok {
			continue
		}
		c.n = n
		if mode != "hybrid" && len(group) >= wordStreamVerifyBatch && c.rank != group[len(group)-1].rank {
			if err := consume(); err != nil {
				return nil, err
			}
			if len(picked) >= want {
				break
			}
			group = group[:0]
		}
		group = append(group, c)
		if mode == "hybrid" && len(group) >= max(want, 32) {
			if err := consume(); err != nil {
				return nil, err
			}
			if len(picked) >= want {
				break
			}
			group = group[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading ranked word matches: %w", err)
	}
	if len(picked) < want && len(group) > 0 {
		if err := consume(); err != nil {
			return nil, err
		}
	}
	return picked, nil
}

// selectWordPageFromExactSet ranks a complete, small superset of candidate
// rowids (such as every hit of a rare quoted phrase) by matched-word count.
func selectWordPageFromExactSet(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	rawIDs []int64, sessionRank map[string]int, where string, whereArgs []any,
	offset, need int, ranked bool,
) ([]ContentMatch, error) {
	scoped, err := lookupCandidateMeta(ctx, tx, rawIDs, sessionRank)
	if err != nil || len(scoped) == 0 {
		return nil, err
	}
	slices.SortFunc(scoped, func(a, b wordCandidate) int { return cmp.Compare(a.id, b.id) })
	scoped, err = addTermCountsForCandidates(ctx, tx, scoped, "", q.terms)
	if err != nil {
		return nil, err
	}
	all := len(q.terms)
	byTier := make([][]wordCandidate, all+1)
	for _, c := range scoped {
		if c.n >= 1 && c.n <= all {
			byTier[c.n] = append(byTier[c.n], c)
		}
	}
	want := offset + need
	var picked []wordCandidate
	for floor := all; floor >= 1 && len(picked) < want; floor-- {
		tier := byTier[floor]
		if len(tier) == 0 {
			continue
		}
		limit := 0
		if !ranked {
			slices.SortFunc(tier, compareRecencyCandidate)
			limit = want - len(picked)
		}
		verified, err := verifyWordCandidates(ctx, tx, tier, where, whereArgs, limit)
		if err != nil {
			return nil, err
		}
		picked = append(picked, verified...)
	}
	if len(picked) == 0 {
		return nil, nil
	}
	if ranked {
		if err := populateRankedRowsTemp(ctx, tx, picked); err != nil {
			return nil, err
		}
		return rankAndHydrateTempRows(ctx, tx, f, q, true, offset, need)
	}
	if offset >= len(picked) {
		return nil, nil
	}
	return hydrateContentWordPage(ctx, tx, f, q, picked[offset:min(len(picked), want)])
}

// selectRecencyWordPage handles substring mode (ordered by matched words DESC,
// then session recency DESC, session_id ASC, ordinal ASC, id ASC). It uses the
// rare-term pigeonhole bound to settle tiers above the common-term count in
// milliseconds, then walks scoped sessions newest-first using the covering
// message index and in-SQLite rowid-bounded FTS5 joins, stopping as soon as
// the highest remaining tier fills offset+need.
func selectRecencyWordPage(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	sessions []contentSession, sessionRank map[string]int,
	where string, whereArgs []any, offset, need int,
) ([]ContentMatch, error) {
	all := len(q.terms)
	want := offset + need
	probed, err := probeWordTerms(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	c := len(probed.commonIdxs)

	// Collect all tiers strictly above c from the union of rare terms.
	// When c == 0, every matching message in the archive is in rareScoped.
	rareScoped, err := scoreRareUnion(ctx, tx, q, probed, sessionRank)
	if err != nil {
		return nil, err
	}
	var highMatches []wordCandidate
	var emittedIDs []int64
	emittedSet := make(map[int64]struct{})
	markEmitted := func(id int64) {
		if _, dup := emittedSet[id]; !dup {
			emittedSet[id] = struct{}{}
			emittedIDs = append(emittedIDs, id)
		}
	}
	if len(rareScoped) > 0 {
		byTier := make([][]wordCandidate, all+1)
		for _, cand := range rareScoped {
			if cand.n > c && cand.n <= all {
				byTier[cand.n] = append(byTier[cand.n], cand)
			}
		}
		for floor := all; floor > c && len(highMatches) < want; floor-- {
			tier := byTier[floor]
			if len(tier) == 0 {
				continue
			}
			slices.SortFunc(tier, compareRecencyCandidate)
			verified, err := verifyWordCandidates(ctx, tx, tier, where, whereArgs, want-len(highMatches))
			if err != nil {
				return nil, err
			}
			highMatches = append(highMatches, verified...)
		}
		for _, cand := range rareScoped {
			if cand.n > c {
				markEmitted(cand.id)
			}
		}
	}
	if c == 0 || len(highMatches) >= want {
		if offset >= len(highMatches) {
			return nil, nil
		}
		return hydrateContentWordPage(ctx, tx, f, q, highMatches[offset:min(len(highMatches), want)])
	}

	commonTerms := make([]string, c)
	for i, idx := range probed.commonIdxs {
		commonTerms[i] = q.terms[idx]
	}
	commonAllMatch := strings.Join(commonTerms, " AND ")
	if q.match != "" {
		commonAllMatch = "(" + q.match + ") AND " + commonAllMatch
	}
	maxRemTier := c
	if c >= 2 {
		allCommonIDs, complete, err := ftsProbeMatch(ctx, tx, "content", commonAllMatch, wordRareProbeLimit)
		if err != nil {
			return nil, err
		}
		if complete {
			seen := make(map[int64]struct{}, len(allCommonIDs))
			var tierC []wordCandidate
			if len(allCommonIDs) > 0 {
				scopedCommon, err := lookupCandidateMeta(ctx, tx, allCommonIDs, sessionRank)
				if err != nil {
					return nil, err
				}
				for _, cand := range scopedCommon {
					if _, skip := emittedSet[cand.id]; skip {
						continue
					}
					cand.n = c
					seen[cand.id] = struct{}{}
					tierC = append(tierC, cand)
				}
			}
			for _, cand := range rareScoped {
				if cand.n == c {
					if _, skip := emittedSet[cand.id]; skip {
						continue
					}
					if _, dup := seen[cand.id]; dup {
						continue
					}
					seen[cand.id] = struct{}{}
					tierC = append(tierC, cand)
				}
			}
			slices.SortFunc(tierC, compareRecencyCandidate)
			verified, err := verifyWordCandidates(ctx, tx, tierC, where, whereArgs, want-len(highMatches))
			if err != nil {
				return nil, err
			}
			highMatches = append(highMatches, verified...)
			for _, cand := range tierC {
				markEmitted(cand.id)
			}
			if len(highMatches) >= want {
				if offset >= len(highMatches) {
					return nil, nil
				}
				return hydrateContentWordPage(ctx, tx, f, q, highMatches[offset:min(len(highMatches), want)])
			}
			maxRemTier = c - 1
		}
	}

	// Prepare small temp tables used across the session batches.
	for _, stmt := range []string{
		`CREATE TEMP TABLE IF NOT EXISTS content_word_emitted (id INTEGER PRIMARY KEY)`,
		`DELETE FROM content_word_emitted`,
		`CREATE TEMP TABLE IF NOT EXISTS content_word_rare (id INTEGER PRIMARY KEY, n INTEGER NOT NULL)`,
		`DELETE FROM content_word_rare`,
		`CREATE TEMP TABLE IF NOT EXISTS content_word_counts (
			n INTEGER NOT NULL, session_rank INTEGER NOT NULL, ordinal INTEGER NOT NULL, id INTEGER NOT NULL,
			PRIMARY KEY (n, session_rank, ordinal, id)) WITHOUT ROWID`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return nil, fmt.Errorf("preparing word batch tables: %w", err)
		}
	}
	hasEmitted := len(emittedIDs) > 0
	if hasEmitted {
		emittedJSON, err := json.Marshal(emittedIDs)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO content_word_emitted(id) SELECT value FROM json_each(?)`, string(emittedJSON)); err != nil {
			return nil, err
		}
	}
	var remainingRare []wordCandidate
	for _, cand := range rareScoped {
		if _, skip := emittedSet[cand.id]; !skip && cand.n >= 1 && cand.n <= maxRemTier {
			remainingRare = append(remainingRare, cand)
		}
	}
	hasRare := len(remainingRare) > 0
	if hasRare {
		if err := insertTempRareCounts(ctx, tx, remainingRare); err != nil {
			return nil, err
		}
	}

	commonTermsJSON, err := json.Marshal(commonTerms)
	if err != nil {
		return nil, err
	}
	selectTierStmt, err := tx.PrepareContext(ctx,
		`SELECT c.id, c.n, c.session_rank, c.ordinal
		FROM content_word_counts c
		CROSS JOIN messages m ON m.id = c.id
		CROSS JOIN sessions s ON s.id = m.session_id
		WHERE c.n = ? AND `+where+`
		ORDER BY c.session_rank ASC, c.ordinal ASC, c.id ASC
		LIMIT ?`,
	)
	if err != nil {
		return nil, fmt.Errorf("preparing tier filter: %w", err)
	}
	defer selectTierStmt.Close()
	tierQueryArgs := make([]any, 2+len(whereArgs))
	copy(tierQueryArgs[1:1+len(whereArgs)], whereArgs)
	fetchTier := func(n, limit int) ([]wordCandidate, error) {
		tierQueryArgs[0] = n
		tierQueryArgs[len(tierQueryArgs)-1] = limit
		rows, err := selectTierStmt.QueryContext(ctx, tierQueryArgs...)
		if err != nil {
			return nil, fmt.Errorf("filtering word matches: %w", err)
		}
		defer rows.Close()
		var out []wordCandidate
		for rows.Next() {
			var cand wordCandidate
			if err := rows.Scan(&cand.id, &cand.n, &cand.sessionRank, &cand.ordinal); err != nil {
				return nil, fmt.Errorf("scanning filtered word match: %w", err)
			}
			out = append(out, cand)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("reading filtered word matches: %w", err)
		}
		return out, rows.Close()
	}

	rem := want - len(highMatches)
	tiers := make([][]wordCandidate, maxRemTier+1)
	budget := wordWalkFirstBatch
	pos := 0
	for pos < len(sessions) {
		startPos := pos
		held := 0
		for pos < len(sessions) && (pos == startPos || held < budget) {
			held += max(sessions[pos].messages, 1)
			pos++
		}
		batchSessionIDs := make([]string, pos-startPos)
		for i := startPos; i < pos; i++ {
			batchSessionIDs[i-startPos] = sessions[i].id
		}
		if budget < wordWalkMaxBatch {
			budget = min(budget*4, wordWalkMaxBatch)
		}

		hasRows, err := populateBatchTemp(ctx, tx, batchSessionIDs, startPos, hasEmitted, wordIntervalGap)
		if err != nil {
			return nil, err
		}
		if !hasRows {
			continue
		}

		// Fast path when maxRemTier == c >= 2: check commonAllMatch on this
		// batch first so a batch that already fills tier c skips scanning each
		// individual common term.
		if maxRemTier == c && c >= 2 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM content_word_counts`); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO content_word_counts(n, session_rank, ordinal, id)
				SELECT ?, b.session_rank, b.ordinal, f.rowid
				FROM content_word_intervals iv
				CROSS JOIN messages_fts f ON f.content MATCH ? AND f.rowid BETWEEN iv.lo AND iv.hi
				CROSS JOIN content_word_batch b ON b.id = f.rowid`,
				c, commonAllMatch,
			); err != nil {
				return nil, fmt.Errorf("counting all-common batch matches: %w", err)
			}
			if hasRare {
				if _, err := tx.ExecContext(ctx,
					`INSERT OR IGNORE INTO content_word_counts(n, session_rank, ordinal, id)
					SELECT r.n, b.session_rank, b.ordinal, r.id
					FROM content_word_rare r
					CROSS JOIN content_word_batch b ON b.id = r.id
					WHERE r.n = ?`, c,
				); err != nil {
					return nil, fmt.Errorf("merging rare batch matches: %w", err)
				}
			}
			got, err := fetchTier(c, rem-len(tiers[c]))
			if err != nil {
				return nil, err
			}
			tiers[c] = append(tiers[c], got...)
			if len(tiers[c]) >= rem {
				break
			}
			if len(tiers[c])+len(tiers[c-1]) >= rem {
				continue
			}
		}

		// Filter batch by q.match first when a common quoted phrase is required.
		if q.match != "" {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM content_word_batch WHERE id NOT IN (
					SELECT f.rowid FROM content_word_intervals iv
					CROSS JOIN messages_fts f ON f.content MATCH ? AND f.rowid BETWEEN iv.lo AND iv.hi
				)`, q.match,
			); err != nil {
				return nil, fmt.Errorf("filtering batch phrase matches: %w", err)
			}
			ok, err := writeBatchIntervals(ctx, tx, wordIntervalGap)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM content_word_counts`); err != nil {
			return nil, err
		}
		if hasRare {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO content_word_counts(n, session_rank, ordinal, id)
				SELECT COALESCE(r.n, count(*)), b.session_rank, b.ordinal, f.rowid
				FROM json_each(?) t
				CROSS JOIN content_word_intervals iv
				CROSS JOIN messages_fts f ON f.content MATCH t.value AND f.rowid BETWEEN iv.lo AND iv.hi
				CROSS JOIN content_word_batch b ON b.id = f.rowid
				LEFT JOIN content_word_rare r ON r.id = f.rowid
				GROUP BY f.rowid`,
				string(commonTermsJSON),
			); err != nil {
				return nil, fmt.Errorf("counting batch word matches: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO content_word_counts(n, session_rank, ordinal, id)
				SELECT r.n, b.session_rank, b.ordinal, r.id
				FROM content_word_rare r
				CROSS JOIN content_word_batch b ON b.id = r.id`,
			); err != nil {
				return nil, fmt.Errorf("merging rare batch matches: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO content_word_counts(n, session_rank, ordinal, id)
				SELECT count(*), b.session_rank, b.ordinal, f.rowid
				FROM json_each(?) t
				CROSS JOIN content_word_intervals iv
				CROSS JOIN messages_fts f ON f.content MATCH t.value AND f.rowid BETWEEN iv.lo AND iv.hi
				CROSS JOIN content_word_batch b ON b.id = f.rowid
				GROUP BY f.rowid`,
				string(commonTermsJSON),
			); err != nil {
				return nil, fmt.Errorf("counting batch word matches: %w", err)
			}
		}

		above := 0
		if maxRemTier == c && c >= 2 {
			above = len(tiers[c])
		}
		for n := maxRemTier; n >= 1; n-- {
			if maxRemTier == c && c >= 2 && n == c {
				continue
			}
			if above >= rem {
				break
			}
			needHere := rem - above - len(tiers[n])
			if needHere > 0 {
				got, err := fetchTier(n, needHere)
				if err != nil {
					return nil, err
				}
				tiers[n] = append(tiers[n], got...)
			}
			above += len(tiers[n])
		}
		if len(tiers[maxRemTier]) >= rem {
			break
		}
	}

	combined := highMatches
	for n := maxRemTier; n >= 1 && len(combined) < want; n-- {
		take := min(len(tiers[n]), want-len(combined))
		combined = append(combined, tiers[n][:take]...)
	}
	if offset >= len(combined) {
		return nil, nil
	}
	return hydrateContentWordPage(ctx, tx, f, q, combined[offset:min(len(combined), want)])
}

func insertTempRareCounts(ctx context.Context, tx *sql.Tx, rows []wordCandidate) error {
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO content_word_rare(id, n) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, cand := range rows {
		if _, err := stmt.ExecContext(ctx, cand.id, cand.n); err != nil {
			return err
		}
	}
	return stmt.Close()
}

func insertRankedWordRows(ctx context.Context, tx *sql.Tx, rows []wordCandidate) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal) VALUES (?, ?, NULL, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	added := 0
	for _, cand := range rows {
		res, err := stmt.ExecContext(ctx, cand.id, cand.n, cand.ordinal)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added += int(n)
		}
	}
	return added, stmt.Close()
}

func populateRankedRowsTemp(ctx context.Context, tx *sql.Tx, rows []wordCandidate) error {
	for _, stmt := range []string{
		`CREATE TEMP TABLE IF NOT EXISTS content_word_rows (
			id INTEGER PRIMARY KEY, n INTEGER NOT NULL, sort_key, ordinal INTEGER NOT NULL)`,
		`DELETE FROM content_word_rows`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("preparing ranked word rows: %w", err)
		}
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, r.id, r.n, r.rank, r.ordinal); err != nil {
			return err
		}
	}
	return nil
}

func populateWordScopeSessions(ctx context.Context, tx *sql.Tx, sessions []contentSession) error {
	for _, stmt := range []string{
		`CREATE TEMP TABLE IF NOT EXISTS content_word_scope_sessions (id TEXT PRIMARY KEY) WITHOUT ROWID`,
		`DELETE FROM content_word_scope_sessions`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("preparing word session scope: %w", err)
		}
	}
	ids := make([]string, len(sessions))
	for i, session := range sessions {
		ids[i] = session.id
	}
	return queryChunked(ids, func(chunk []string) error {
		_, args := InPlaceholders(chunk)
		values := strings.TrimSuffix(strings.Repeat("(?),", len(chunk)), ",")
		if _, err := tx.ExecContext(ctx, `INSERT INTO content_word_scope_sessions VALUES `+values, args...); err != nil {
			return fmt.Errorf("populating word session scope: %w", err)
		}
		return nil
	})
}

// selectRankedWordPage handles fts and hybrid modes (ordered by matched words
// DESC, then BM25 rank ASC). All heavy joins stay inside SQLite C code.
func selectRankedWordPage(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	sessions []contentSession, sessionRank map[string]int, scopeMessages int64,
	where string, whereArgs []any, offset, need int,
) ([]ContentMatch, error) {
	all := len(q.terms)
	want := offset + need
	allMatch := strings.Join(q.terms, " AND ")
	if q.match != "" {
		allMatch = "(" + q.match + ") AND " + allMatch
	}

	for _, stmt := range []string{
		`CREATE TEMP TABLE IF NOT EXISTS content_word_rows (
			id INTEGER PRIMARY KEY, n INTEGER NOT NULL, sort_key, ordinal INTEGER NOT NULL)`,
		`DELETE FROM content_word_rows`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return nil, fmt.Errorf("preparing ranked word rows: %w", err)
		}
	}

	// Probe all-words globally first: when rare (<= wordRareProbeLimit), we get
	// the entire top tier in one fast FTS query.
	allIDs, allComplete, err := ftsProbeMatch(ctx, tx, "content", allMatch, wordRareProbeLimit)
	if err != nil {
		return nil, err
	}

	var totalArchiveMessages int64
	_ = tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM stats WHERE key = 'message_count'`).Scan(&totalArchiveMessages)
	useScopedIndex := scopeMessages <= wordScopedIndexMaxMessages && (totalArchiveMessages == 0 || scopeMessages*2 <= totalArchiveMessages)

	scopedLoaded := false
	scopedHasRows := false
	loadAllScoped := func() error {
		if scopedLoaded {
			return nil
		}
		scopedLoaded = true
		sids := make([]string, len(sessions))
		for i, s := range sessions {
			sids[i] = s.id
		}
		var err error
		scopedHasRows, err = populateBatchTemp(ctx, tx, sids, 0, false, wordIntervalGap)
		return err
	}

	total := 0
	allHasRank := false
	if allComplete {
		if len(allIDs) > 0 {
			scopedAll, err := lookupCandidateMeta(ctx, tx, allIDs, sessionRank)
			if err != nil {
				return nil, err
			}
			for i := range scopedAll {
				scopedAll[i].n = all
			}
			verified, err := verifyWordCandidates(ctx, tx, scopedAll, where, whereArgs, 0)
			if err != nil {
				return nil, err
			}
			if len(verified) > 0 {
				if err := populateRankedRowsTemp(ctx, tx, verified); err != nil {
					return nil, err
				}
				total = len(verified)
			}
		}
	} else if useScopedIndex {
		if err := loadAllScoped(); err != nil {
			return nil, err
		}
		if scopedHasRows {
			rankExpr := "NULL"
			if q.match == "" {
				rankExpr = "f.rank"
				allHasRank = true
			}
			res, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal)
				SELECT m.id, ?, `+rankExpr+`, m.ordinal
				FROM content_word_intervals iv
				CROSS JOIN messages_fts f ON f.content MATCH ? AND f.rowid BETWEEN iv.lo AND iv.hi
				CROSS JOIN content_word_batch b ON b.id = f.rowid
				CROSS JOIN messages m ON m.id = b.id
				CROSS JOIN sessions s ON s.id = m.session_id
				WHERE `+where,
				append([]any{all, allMatch}, whereArgs...)...,
			)
			if err != nil {
				return nil, fmt.Errorf("filtering all-word matches: %w", err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				total = int(n)
			}
		}
	} else {
		if err := populateWordScopeSessions(ctx, tx, sessions); err != nil {
			return nil, err
		}
		rankExpr := "NULL"
		if q.match == "" {
			rankExpr = "f.rank"
			allHasRank = true
		}
		args := make([]any, 0, 2+len(whereArgs))
		args = append(args, all, allMatch)
		args = append(args, whereArgs...)
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal)
			SELECT m.id, ?, `+rankExpr+`, m.ordinal
			FROM messages_fts f
			CROSS JOIN messages m ON m.id = f.rowid
			CROSS JOIN sessions s ON s.id = m.session_id
			WHERE f.content MATCH ? AND m.session_id IN (SELECT id FROM content_word_scope_sessions) AND `+where,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("filtering all-word matches: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			total = int(n)
		}
	}

	if total >= want || all == 1 {
		if total == 0 {
			return nil, nil
		}
		if allHasRank {
			return hydrateRankedTempRowsDirect(ctx, tx, f, q, offset, need)
		}
		return rankAndHydrateTempRows(ctx, tx, f, q, q.match != "", offset, need)
	}

	// Lower tiers (n < all).
	// Fast path 1: scoped archive via covering index + in-SQLite rowid-interval
	// join (zero per-row CGO crossings, zero random messages table lookups).
	if useScopedIndex {
		if err := loadAllScoped(); err != nil {
			return nil, err
		}
		if !scopedHasRows {
			return finishRankedTempRows(ctx, tx, f, q, total, offset, need)
		}
		if q.match != "" {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM content_word_batch WHERE id NOT IN (
					SELECT f.rowid FROM content_word_intervals iv
					CROSS JOIN messages_fts f ON f.content MATCH ? AND f.rowid BETWEEN iv.lo AND iv.hi
				)`, q.match,
			); err != nil {
				return nil, fmt.Errorf("filtering scoped phrase matches: %w", err)
			}
			ok, err := writeBatchIntervals(ctx, tx, wordIntervalGap)
			if err != nil {
				return nil, err
			}
			if !ok {
				return finishRankedTempRows(ctx, tx, f, q, total, offset, need)
			}
		}
		for _, stmt := range []string{
			`CREATE TEMP TABLE IF NOT EXISTS content_word_scope (
				n INTEGER NOT NULL, id INTEGER NOT NULL, PRIMARY KEY (n, id)) WITHOUT ROWID`,
			`DELETE FROM content_word_scope`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return nil, err
			}
		}
		termsJSON, err := json.Marshal(q.terms)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO content_word_scope(n, id)
			SELECT count(*), f.rowid
			FROM json_each(?) t
			CROSS JOIN content_word_intervals iv
			CROSS JOIN messages_fts f ON f.content MATCH t.value AND f.rowid BETWEEN iv.lo AND iv.hi
			CROSS JOIN content_word_batch b ON b.id = f.rowid
			GROUP BY f.rowid
			HAVING count(*) < ?`,
			string(termsJSON), all,
		); err != nil {
			return nil, fmt.Errorf("counting scoped word matches: %w", err)
		}
		for floor := all - 1; floor >= 1 && total < want; floor-- {
			res, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal)
				SELECT m.id, sc.n, NULL, m.ordinal
				FROM content_word_scope sc
				CROSS JOIN messages m ON m.id = sc.id
				CROSS JOIN sessions s ON s.id = m.session_id
				WHERE sc.n = ? AND `+where,
				append([]any{floor}, whereArgs...)...,
			)
			if err != nil {
				return nil, fmt.Errorf("filtering word matches: %w", err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				total += int(n)
			}
		}
		return finishRankedTempRows(ctx, tx, f, q, total, offset, need)
	}

	probed, err := probeWordTerms(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	c := len(probed.commonIdxs)

	// Fast path 2: unscoped with rare terms — pigeonhole bound resolves all
	// tiers > c (and all tiers when c == 0) from the rare union.
	rareScoped, err := scoreRareUnion(ctx, tx, q, probed, sessionRank)
	if err != nil {
		return nil, err
	}
	if len(rareScoped) > 0 {
		byTier := make([][]wordCandidate, all)
		for _, cand := range rareScoped {
			if cand.n > c && cand.n < all {
				byTier[cand.n] = append(byTier[cand.n], cand)
			}
		}
		for floor := all - 1; floor > c && total < want; floor-- {
			if len(byTier[floor]) == 0 {
				continue
			}
			v, err := verifyWordCandidates(ctx, tx, byTier[floor], where, whereArgs, 0)
			if err != nil {
				return nil, err
			}
			added, err := insertRankedWordRows(ctx, tx, v)
			if err != nil {
				return nil, err
			}
			total += added
		}
	}
	if c == 0 || total >= want {
		return finishRankedTempRows(ctx, tx, f, q, total, offset, need)
	}

	if allComplete {
		if err := populateWordScopeSessions(ctx, tx, sessions); err != nil {
			return nil, err
		}
	}

	// Fast path 3: unscoped with c >= 2 common terms — check tier n == c via
	// the intersection of the c common terms before scanning every individual
	// common term across the entire archive.
	if c >= 2 && c < all {
		commonTerms := make([]string, c)
		for i, idx := range probed.commonIdxs {
			commonTerms[i] = q.terms[idx]
		}
		commonAllMatch := strings.Join(commonTerms, " AND ")
		if q.match != "" {
			commonAllMatch = "(" + q.match + ") AND " + commonAllMatch
		}
		args := make([]any, 0, 2+len(whereArgs))
		args = append(args, c, commonAllMatch)
		args = append(args, whereArgs...)
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal)
			SELECT m.id, ?, NULL, m.ordinal
			FROM messages_fts f
			CROSS JOIN messages m ON m.id = f.rowid
			CROSS JOIN sessions s ON s.id = m.session_id
			WHERE f.content MATCH ? AND m.session_id IN (SELECT id FROM content_word_scope_sessions) AND `+where,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("filtering word matches: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			total += int(n)
		}
		var rareTierC []wordCandidate
		for _, cand := range rareScoped {
			if cand.n == c {
				rareTierC = append(rareTierC, cand)
			}
		}
		if len(rareTierC) > 0 {
			v, err := verifyWordCandidates(ctx, tx, rareTierC, where, whereArgs, 0)
			if err != nil {
				return nil, err
			}
			added, err := insertRankedWordRows(ctx, tx, v)
			if err != nil {
				return nil, err
			}
			total += added
		}
		if total >= want {
			return finishRankedTempRows(ctx, tx, f, q, total, offset, need)
		}
	}

	// Fallback for unscoped BM25 queries that still need tiers below c.
	if err := buildContentWordHits(ctx, tx, q); err != nil {
		return nil, err
	}
	topFloor := all - 1
	if c >= 2 && c < all {
		topFloor = c - 1
	} else if c < all-1 {
		topFloor = c
	}
	for floor := topFloor; floor >= 1 && total < want; floor-- {
		args := make([]any, 0, 1+len(whereArgs))
		args = append(args, floor)
		args = append(args, whereArgs...)
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO content_word_rows(id, n, sort_key, ordinal)
			SELECT m.id, h.n, NULL, m.ordinal
			FROM content_word_hits h
			CROSS JOIN messages m ON m.id = h.id
			CROSS JOIN sessions s ON s.id = m.session_id
			WHERE h.n = ? AND m.session_id IN (SELECT id FROM content_word_scope_sessions) AND `+where,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("filtering word matches: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			total += int(n)
		}
	}
	return finishRankedTempRows(ctx, tx, f, q, total, offset, need)
}

func finishRankedTempRows(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	total, offset, need int,
) ([]ContentMatch, error) {
	if total == 0 {
		return nil, nil
	}
	return rankAndHydrateTempRows(ctx, tx, f, q, q.match != "", offset, need)
}

func rankedOrderSQL(mode string) string {
	if mode == "hybrid" {
		return "n DESC, sort_key ASC, id ASC"
	}
	return "n DESC, sort_key ASC, ordinal ASC, id ASC"
}

func scanWordCandidateIDs(ctx context.Context, tx *sql.Tx, label, query string, args ...any) ([]wordCandidate, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	defer rows.Close()
	var picked []wordCandidate
	for rows.Next() {
		var c wordCandidate
		if err := rows.Scan(&c.id, &c.n); err != nil {
			return nil, err
		}
		picked = append(picked, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return picked, nil
}

func hydrateRankedTempRowsDirect(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	offset, need int,
) ([]ContentMatch, error) {
	picked, err := scanWordCandidateIDs(ctx, tx, "selecting ranked word matches",
		`SELECT id, n FROM content_word_rows ORDER BY `+rankedOrderSQL(f.Mode)+` LIMIT ? OFFSET ?`,
		need, offset,
	)
	if err != nil {
		return nil, err
	}
	return hydrateContentWordPage(ctx, tx, f, q, picked)
}

func rankAndHydrateTempRows(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	usePhraseMatch bool, offset, need int,
) ([]ContentMatch, error) {
	var low, high sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT min(id), max(id) FROM content_word_rows`).Scan(&low, &high); err != nil {
		return nil, err
	}
	if !low.Valid || !high.Valid {
		return nil, nil
	}
	match := q.snippetTerm()
	if usePhraseMatch && q.match != "" {
		match = q.match
	}
	order := "r.n DESC, f.rank ASC, r.ordinal ASC, r.id ASC"
	if f.Mode == "hybrid" {
		order = "r.n DESC, f.rank ASC, r.id ASC"
	}
	picked, err := scanWordCandidateIDs(ctx, tx, "ranking word matches",
		`SELECT r.id, r.n
		FROM messages_fts f
		CROSS JOIN content_word_rows r ON r.id = f.rowid
		WHERE f.content MATCH ? AND f.rowid BETWEEN ? AND ?
		ORDER BY `+order+`
		LIMIT ? OFFSET ?`,
		match, low.Int64, high.Int64, need, offset,
	)
	if err != nil {
		return nil, err
	}
	return hydrateContentWordPage(ctx, tx, f, q, picked)
}

// wordSnippetTargets extracts the unique leading words of q.forms once per
// page so snippet centering avoids re-splitting forms on every word of body.
func wordSnippetTargets(q contentWords) []string {
	var targets []string
	seen := make(map[string]struct{})
	for _, forms := range q.forms {
		for _, form := range forms {
			parts := strings.FieldsFunc(form, isWordBreak)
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

// wordSnippetSpan locates the exact pattern or the first whole word matching a
// query form in body. It reports false only when FTS5 matched via stemming
// outside the regular forms list.
func wordSnippetSpan(body, pattern string, targets []string) (int, int, bool) {
	if start, end, ok := TextSpan(body, pattern); ok {
		return start, end, true
	}
	offset := 0
	for word := range strings.FieldsFuncSeq(body, isWordBreak) {
		offset += strings.Index(body[offset:], word)
		if slices.Contains(targets, textmatch.Fold(word)) {
			return offset, offset + len(word), true
		}
		offset += len(word)
	}
	return 0, 0, false
}

// hydrateContentWordPage fetches full message rows for picked in picked's exact
// order and builds snippets in Go without re-scanning messages_fts per row.
func hydrateContentWordPage(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords,
	picked []wordCandidate,
) ([]ContentMatch, error) {
	if len(picked) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(picked))
	for i, c := range picked {
		ids[i] = c.id
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	body := "COALESCE(m.dialogue_text, m.content)"
	if f.Mode == "hybrid" {
		body = "''"
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT m.id, m.session_id, s.project, s.agent, s.transcript_revision,
			m.role, m.ordinal, COALESCE(m.timestamp,''), `+body+`
		FROM json_each(?) j
		CROSS JOIN messages m ON m.id = j.value
		CROSS JOIN sessions s ON s.id = m.session_id`,
		string(list),
	)
	if err != nil {
		return nil, fmt.Errorf("hydrating word matches: %w", err)
	}
	defer rows.Close()
	type fetchedRow struct {
		match ContentMatch
		body  string
	}
	byID := make(map[int64]fetchedRow, len(picked))
	for rows.Next() {
		var id int64
		var fr fetchedRow
		fr.match.Location = "message"
		if err := rows.Scan(
			&id, &fr.match.SessionID, &fr.match.Project, &fr.match.Agent,
			&fr.match.TranscriptRevision, &fr.match.Role, &fr.match.Ordinal,
			&fr.match.Timestamp, &fr.body,
		); err != nil {
			return nil, fmt.Errorf("scanning word match: %w", err)
		}
		byID[id] = fr
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading word matches: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing word matches: %w", err)
	}

	targets := wordSnippetTargets(q)
	out := make([]ContentMatch, 0, len(picked))
	var ftsSnippetStmt *sql.Stmt
	for _, c := range picked {
		fr, ok := byID[c.id]
		if !ok {
			continue
		}
		m := fr.match
		m.MatchedWords = c.n
		if f.Mode == "hybrid" {
			out = append(out, m)
			continue
		}
		if start, end, found := wordSnippetSpan(fr.body, f.Pattern, targets); found {
			m.Snippet = f.BuildSnippet(fr.body, start, end)
		} else {
			if ftsSnippetStmt == nil {
				ftsSnippetStmt, err = tx.PrepareContext(ctx,
					`SELECT snippet(messages_fts, 0, '', '', '...', 32)
					FROM messages_fts WHERE rowid = ? AND messages_fts.content MATCH ?`,
				)
				if err != nil {
					return nil, fmt.Errorf("preparing word snippet: %w", err)
				}
				defer ftsSnippetStmt.Close()
			}
			var fragment string
			_ = ftsSnippetStmt.QueryRowContext(ctx, c.id, q.snippetTerm()).Scan(&fragment)
			m.Snippet = f.SemanticSnippet(fr.body, fragment)
		}
		out = append(out, m)
	}
	return out, nil
}

func wordPreview(f ContentSearchFilter, body string, targets []string, fallback func() string) string {
	if start, end, found := wordSnippetSpan(body, f.Pattern, targets); found {
		return f.BuildSnippet(body, start, end)
	}
	return f.SemanticSnippet(body, fallback())
}

// lexicalMessageFilter is the scope, system, and anchor filter the substring
// search applies to messages.
func lexicalMessageFilter(f ContentSearchFilter) contentWordFilter {
	sessionsWhere, sessionsArgs := contentScopeWhere(f)
	where := DialoguePredicate("m") + " AND " + LexicalAnchorScopeSQL(f, "s", "m", SQLiteQueryDialect())
	if f.ExcludeSystem {
		where += " AND m.is_system = 0 AND " + SystemPrefixSQL("m.content", "m.role")
	}
	return contentWordFilter{
		sessionsWhere: sessionsWhere, sessionsArgs: sessionsArgs,
		where: where,
	}
}

// searchContentWords lists messages by how many query words they hold. With
// exact set, matches holding the whole pattern come first, from every
// selected source, in substring order.
func (db *DB) searchContentWords(
	ctx context.Context, f ContentSearchFilter, q contentWords, exact bool,
) (ContentSearchPage, error) {
	search := func(tx *sql.Tx, candidates substringCandidateFilters) ([]ContentMatch, error) {
		var err error
		var matches []ContentMatch
		total := 0
		filter := lexicalMessageFilter(f)
		if exact {
			if matches, total, err = exactContentRows(ctx, tx, f, candidates, q.wordCount()); err != nil {
				return nil, err
			}
			b := NewQueryBuilder(SQLiteQueryDialect(), 0)
			const column = "COALESCE(m.dialogue_text, m.content)"
			listed := f.MessageMatch(
				func() string { return substringContainsPredicate(b, column, f.Pattern) },
				func() string { return b.ContainsPredicate(column, f.Pattern) })
			filter.where += " AND NOT (" + listed + ")"
			filter.args = append(filter.args, b.args...)
		}
		if len(matches) > f.Limit {
			return matches, nil
		}
		offset, need := max(0, f.Cursor-total), f.Limit+1-len(matches)
		if q.literal {
			words, err := db.literalWordRows(ctx, tx, f, q, filter, candidates.sessions, offset, need)
			return append(matches, words...), err
		}
		words, err := selectContentWordPage(ctx, tx, f, q, filter, offset, need)
		return append(matches, words...), err
	}
	var matches []ContentMatch
	var err error
	if exact {
		matches, err = searchWithSubstringCandidates(ctx, db, f, [][]string{{f.Pattern}}, search)
	} else {
		snapshot, snapshotErr := db.BeginMessageSnapshot(ctx)
		if snapshotErr != nil {
			return ContentSearchPage{}, snapshotErr
		}
		matches, err = search(snapshot.tx, substringCandidateFilters{})
		_ = snapshot.Close()
	}
	if err != nil {
		return ContentSearchPage{}, err
	}
	return db.contentMatchPage(ctx, matches, f.Limit, f.Cursor)
}

// literalWordRows checks the message itself because tokenization can drop
// punctuation or split a word in unspaced text.
func (db *DB) literalWordRows(ctx context.Context, tx *sql.Tx, f ContentSearchFilter, q contentWords, filter contentWordFilter, sessions *contentSessions, offset, need int) ([]ContentMatch, error) {
	var out []ContentMatch
	fts := messageFTSQuery{literals: q.terms}
	predicate, args := fts.literalWhere("COALESCE(m.dialogue_text, m.content)")
	const query = `SELECT m.session_id, s.project, s.agent, s.transcript_revision,
		'message', m.role, '', m.ordinal, COALESCE(m.timestamp, ''),
		COALESCE(m.dialogue_text, m.content), '', ?
		FROM messages m JOIN sessions s ON s.id = m.session_id
		WHERE %s AND %s AND m.%s
		ORDER BY julianday(COALESCE(s.ended_at, s.started_at)) DESC, m.session_id, m.ordinal, m.id
		LIMIT ?`
	args = append([]any{q.wordCount()}, args...)
	args = append(args, filter.args...)
	err := walkContentSessions(ctx, tx, substringCandidateFilters{sessions: sessions}, func(scope string, scopeArgs []any) (bool, error) {
		batchArgs := args
		batchArgs = append(batchArgs, scopeArgs...)
		rows, err := scanContentRows(ctx, tx, fmt.Sprintf(query, predicate, filter.where, scope), append(batchArgs, offset+need-len(out)), func(_, body, _ string) string {
			return f.ftsSnippet(body, q.terms[0])
		})
		out = append(out, rows...)
		return len(out) >= offset+need, err
	})
	return out[min(offset, len(out)):], err
}

// substringMaterializeLimit bounds the candidate IDs cached per branch.
var substringMaterializeLimit int64 = 16384

// exactContentRows reads up to Limit+1 substring matches after Cursor and the
// number of substring matches it counted. It reads the scope's sessions in
// batches, newest first, and stops once it holds the page and the row after
// it. A walk that stops early leaves later matches uncounted, so the count is
// exact only when the page has room left.
func exactContentRows(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter,
	candidates substringCandidateFilters, words int,
) ([]ContentMatch, int, error) {
	var out []ContentMatch
	total := 0
	want := f.Cursor + f.Limit + 1
	err := walkContentSessions(ctx, tx, candidates, func(scope string, scopeArgs []any) (bool, error) {
		union, args := substringUnion(f, scope, scopeArgs, candidates)
		if union == "" {
			return true, nil
		}
		rows, n, err := substringBatchRows(ctx, tx, f, union, args, words,
			max(0, f.Cursor-total), f.Limit+1-len(out))
		if err != nil {
			return false, err
		}
		out = append(out, rows...)
		total += n
		return total >= want, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// substringBatchRows reads need matches of union after skipping skip, and
// the number of matches union holds, from one scan. The statement also
// returns the last match when the requested rows hold none, so the count
// survives a skip past every match.
func substringBatchRows(
	ctx context.Context, tx *sql.Tx, f ContentSearchFilter, union string, args []any,
	words, skip, need int,
) ([]ContentMatch, int, error) {
	// Keep source IDs and body columns aligned with substringUnion.
	query := `SELECT session_id, project, agent, transcript_revision, location, role, tool_name,
			ordinal, ts, CASE WHEN rn > ? AND rn < ? THEN CASE src
			WHEN 0 THEN (SELECT COALESCE(dialogue_text, content) FROM messages WHERE id = row_id)
			WHEN 1 THEN (SELECT input_json FROM tool_calls WHERE id = row_id)
			WHEN 2 THEN (SELECT result_content FROM tool_calls WHERE id = row_id)
			WHEN 3 THEN (SELECT content FROM tool_result_events WHERE id = row_id)
			WHEN 4 THEN (SELECT thinking_text FROM messages WHERE id = row_id)
			ELSE snippet END ELSE '' END, '', ?, total FROM (
			SELECT u.*, row_number() OVER (ORDER BY ` + substringOrder + `) AS rn, count(*) OVER () AS total
			FROM (` + union + `) u)
		WHERE rn > ? AND rn <= ? OR rn = total ORDER BY rn`
	args = append([]any{skip, skip + need, words}, args...)
	args = append(args, skip, skip+need)
	total := 0
	rows, err := scanContentRows(ctx, tx, query, args, func(location, body, _ string) string {
		return f.substringSnippet(location, body)
	}, &total)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) > 0 && (total <= skip || total > skip+need) {
		rows = rows[:len(rows)-1]
	}
	return rows, total, nil
}
