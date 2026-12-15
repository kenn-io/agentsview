package db

import (
	"fmt"
	"math"
	"strings"
	"unicode"
)

// TermsRareHitsPG caps how many messages BuildTermsProbeSQLPG counts per
// term. Terms with more hits than this tie for anchoring. A scope holding at
// most this many messages is read directly without a probe, since reading it
// costs no more than probing one term.
const TermsRareHitsPG = 5000

// termsScopeScanMaxPG is the most messages in scope that PlanTermsPG reads
// directly when the anchor has more than TermsRareHitsPG hits and so its
// true count is unknown.
const termsScopeScanMaxPG = 50000

// BuildTermsScopeSizeSQLPG renders a PostgreSQL query returning how many
// messages the sessions in a terms search's scope hold, the planner's
// estimate of how many messages the archive holds (0 before the first
// ANALYZE), and whether term counts can use the trigram index on message
// text. They cannot when schema setup failed to build that index, or when a
// row security policy applies to messages, as on hosted mirrors: ILIKE is
// not leakproof, so PostgreSQL then tests it only after the policy, on every
// row. Without the index each term count reads the archive.
func BuildTermsScopeSizeSQLPG(f ContentSearchFilter, dialect QueryDialect) (string, []any) {
	where, args := termsScopeSQL(f, dialect)
	return `SELECT COALESCE(SUM(message_count), 0),
		COALESCE((SELECT GREATEST(reltuples, 0)::bigint FROM pg_class
			WHERE oid = to_regclass('messages')), 0),
		COALESCE((SELECT indisvalid FROM pg_index
			WHERE indexrelid = to_regclass('idx_messages_dialogue_trgm')
			  AND indrelid = to_regclass('messages')), FALSE)
			AND NOT COALESCE(row_security_active(to_regclass('messages')), FALSE)
		FROM sessions WHERE ` + where, args
}

// termsScopeShareMaxPG is the largest share of the archive, as 1/n, that
// PlanTermsPG reads session by session when the anchor's count is unknown.
// Reading a scope session by session costs about eight times as much per
// message as one parallel scan of the archive.
const termsScopeShareMaxPG = 8

// TermsIndexablePG reports whether the pg_trgm index can find messages
// containing term, which ILIKE matches anywhere in the text. pg_trgm splits
// the term into words of letters and digits and pads a word with two spaces
// before and one after where punctuation inside the term bounds it, but not
// at the term's ends, where the pattern's wildcards are. A word of at least
// two characters yields a useful trigram once it and its padding span three
// characters; with no such word, ILIKE reads every message or nearly every
// one. The database locale decides which non-ASCII
// characters are letters: a C locale counts none, other locales count many,
// including symbols such as Roman numerals. A term counts as indexable only
// when it is both with no non-ASCII letters and with every non-ASCII
// character a letter.
func TermsIndexablePG(term string) bool {
	asciiWord := func(r rune) bool {
		return r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r))
	}
	anyWord := func(r rune) bool { return r >= unicode.MaxASCII || asciiWord(r) }
	return trigramWord([]rune(term), asciiWord) && trigramWord([]rune(term), anyWord)
}

// trigramWord reports whether runes hold a word that yields a pg_trgm
// trigram under the word test, as TermsIndexablePG describes.
func trigramWord(runes []rune, word func(rune) bool) bool {
	for start := 0; start < len(runes); {
		if !word(runes[start]) {
			start++
			continue
		}
		end := start
		for end < len(runes) && word(runes[end]) {
			end++
		}
		span := end - start
		// A one-character word yields only a trigram of padding and that
		// character, which matches most messages.
		if span < 2 {
			start = end
			continue
		}
		if start > 0 {
			span += 2
		}
		if end < len(runes) {
			span++
		}
		if span >= 3 {
			return true
		}
		start = end
	}
	return false
}

// TermsRecountCapPG caps the second count of terms that tied at
// TermsRareHitsPG+1 hits in a scope too large to read directly, so a common
// term does not anchor in place of a rarer one that also passed the first
// cap.
const TermsRecountCapPG = termsScopeScanMaxPG

// BuildTermsProbeSQLPG renders a PostgreSQL query returning, for each term
// in order, how many messages contain it, counting at most limit+1. Callers
// pass only terms TermsIndexablePG accepts, so each count reads the trigram
// index and stays cheap. The counts skip the scope and the eligibility
// checks, so they are upper bounds; a zero means nothing can match.
func BuildTermsProbeSQLPG(terms []string, limit int) (string, []any) {
	b := NewQueryBuilder(PostgresQueryDialect(), 0)
	counts := make([]string, len(terms))
	for i, term := range terms {
		counts[i] = fmt.Sprintf(`(SELECT COUNT(*) FROM (
			SELECT 1 FROM messages m WHERE %s LIMIT %d) hits)`,
			b.ContainsPredicate(termsTextPG("m"), term), limit+1)
	}
	return "SELECT " + strings.Join(counts, ", "), b.Args()
}

// TermsPlanPG says how BuildTermsSearchSQLPG finds the anchor term's
// messages.
type TermsPlanPG struct {
	// Anchor indexes the term whose messages start the search.
	Anchor int
	// ScanScope reads the anchor from every message in scope instead of
	// from the trigram index across the whole archive.
	ScanScope bool
}

// TermsCountPG is one term's BuildTermsProbeSQLPG count.
type TermsCountPG struct {
	// Hits is the term's message count, or -1 when the probe skipped it.
	Hits int64
	// Capped reports that Hits reached the count's limit, so the true
	// count may be larger.
	Capped bool
}

// PlanTermsPG anchors on the term with the fewest probe hits, preferring the
// longest term among ties, since a longer literal is usually rarer. Unprobed
// terms anchor only when no term was probed. With nil counts, as for a small
// scope, without a trigram index, or on CockroachDB, which has no trigram
// indexes, it anchors on the longest term. scopeMessages is the scope's
// message count, or 0 when unknown, and archiveMessages the archive's, or 0
// when unknown.
//
// It reads the scope directly when the scope holds no more messages than the
// anchor has hits. When the anchor's count was capped or is unknown, it reads
// the scope directly when the scope holds at most termsScopeScanMaxPG
// messages or at most 1/termsScopeShareMaxPG of the archive; it reads a
// larger scope from the archive-wide anchor, or in one archive-wide scan,
// which beats a read per session.
func PlanTermsPG(terms []string, counts []TermsCountPG, scopeMessages, archiveMessages int64) TermsPlanPG {
	rank := func(i int) int64 {
		if counts == nil || counts[i].Hits < 0 {
			return math.MaxInt64
		}
		return counts[i].Hits
	}
	var plan TermsPlanPG
	for i := 1; i < len(terms); i++ {
		if r, best := rank(i), rank(plan.Anchor); r != best {
			if r < best {
				plan.Anchor = i
			}
			continue
		}
		if len(terms[i]) > len(terms[plan.Anchor]) {
			plan.Anchor = i
		}
	}
	// A capped count is a lower bound: a scope no larger is still cheaper,
	// but a larger one is as uncertain as with no count.
	anchorHits := rank(plan.Anchor)
	known := counts != nil && counts[plan.Anchor].Hits >= 0
	uncertain := !known || counts[plan.Anchor].Capped
	plan.ScanScope = known && scopeMessages <= anchorHits ||
		uncertain && (scopeMessages <= termsScopeScanMaxPG ||
			scopeMessages <= archiveMessages/termsScopeShareMaxPG)
	return plan
}

func termsTextPG(alias string) string {
	return "COALESCE(" + alias + ".dialogue_text, " + alias + ".content)"
}

// termsUnindexedTextPG is termsTextPG in a form no trigram index matches.
// content is NOT NULL, so the third argument never applies; unlike
// concatenating an empty string, it copies no text.
func termsUnindexedTextPG(alias string) string {
	return "COALESCE(" + alias + ".dialogue_text, " + alias + ".content, '')"
}

// BuildTermsSearchSQLPG renders the PostgreSQL terms query anchored on
// terms[anchor]. It returns the same rows as the SQLite window query
// (buildTermsSearchSQL) without numbering every message of every session that
// holds the terms.
//
// The anchor's messages come from the trigram index, or, when plan.ScanScope
// is set, from reading every message in scope. Each belongs to the exchange
// that starts at the nearest eligible user message at or before it on the
// same session and sidechain branch and ends before the next one. A hit looks
// for that start by walking the primary key back only as far as the previous
// hit on its branch: with no user message in between, the two hits share an
// exchange the earlier hit already found. A long assistant run full of hits
// is therefore walked once rather than once per hit. The candidate exchanges
// are sorted into page order and checked one at a time for the other terms,
// each check scanning only that exchange's messages, until the page is full.
// Bodies are built only for the page.
//
// Callers run the query with a plan for its actual arguments, not a cached
// generic plan: a generic plan cannot see that a pattern has no trigrams and
// may read the whole trigram index for it.
//
// The work grows with the anchor's hits and the messages of the exchanges
// checked, never with the square of a session's length (issue #3942).
// pg_trgm keeps no statistics for ILIKE, so the planner's row estimates for
// these scans can be off by orders of magnitude; the materialized steps keep
// those estimates from choosing the join order.
func BuildTermsSearchSQLPG(
	f ContentSearchFilter, terms []string, plan TermsPlanPG, dialect QueryDialect,
) (string, []any) {
	anchor := plan.Anchor
	where, scopeArgs := termsScopeSQL(f, dialect)
	b := NewQueryBuilder(dialect, len(scopeArgs))
	member := func(alias string) string {
		return alias + ".role IN ('user','assistant') AND " + alias + ".is_system = FALSE AND " +
			PostgresSystemPrefixSQL(alias+".content", alias+".role")
	}
	turn := func(alias string) string {
		return alias + ".role = 'user' AND " + alias + ".is_system = FALSE AND " +
			PostgresSystemPrefixSQL(alias+".content", alias+".role")
	}
	// The exchange's messages: the upper bound uses COALESCE rather than OR
	// so it stays an index condition on the primary key range.
	within := func(alias, exchange string) string {
		return alias + ".session_id = " + exchange + ".session_id" +
			" AND " + alias + ".is_sidechain = " + exchange + ".is_sidechain" +
			" AND " + alias + ".ordinal >= " + exchange + ".start_ordinal" +
			" AND " + alias + ".ordinal <= COALESCE(" + exchange + ".next_start - 1, 9223372036854775807)"
	}

	var checks strings.Builder
	for i, term := range terms {
		if i == anchor {
			continue
		}
		// The text is hidden from the trigram indexes, which would
		// otherwise intersect this exchange's few rows with the term's
		// whole posting list once per exchange.
		fmt.Fprintf(&checks, `
			CROSS JOIN LATERAL (
				SELECT 1 FROM messages x
				WHERE %s AND %s AND %s
				LIMIT 1
			) has_%d`, within("x", "e"), member("x"),
			b.ContainsPredicate(termsUnindexedTextPG("x"), term), i)
	}
	// The archive-wide trigram scan keeps the scope out of the scan: with
	// it, an underestimated scope makes the planner intersect each scoped
	// session's rows with the term's whole posting list.
	var hit string
	if !plan.ScanScope {
		contains := b.ContainsPredicate(termsTextPG("m"), terms[anchor])
		hit = `SELECT m.session_id, m.is_sidechain, m.ordinal, m.role
			FROM messages m
			WHERE ` + contains + `
			  AND ` + member("m")
		if !TermsIndexablePG(terms[anchor]) {
			// A term without trigrams is scanned with only the cheap
			// eligibility tests, which the planner runs in parallel across
			// the archive. The system-message test holds a subplan that
			// keeps a scan serial, and beside it the planner has read the
			// whole trigram index instead. Only user rows need that test,
			// so only they are looked up again. A term with trigrams keeps
			// the single scan, since a lookup per hit costs more there.
			hit = `WITH found AS MATERIALIZED (
				SELECT m.session_id, m.is_sidechain, m.ordinal, m.role FROM messages m
				WHERE ` + contains + `
				  AND m.role IN ('user','assistant') AND m.is_system = FALSE
			)
			SELECT session_id, is_sidechain, ordinal, role FROM found
			WHERE role = 'assistant'
			UNION ALL
			SELECT m.session_id, m.is_sidechain, m.ordinal, m.role
			FROM found
			JOIN messages m ON m.session_id = found.session_id AND m.ordinal = found.ordinal
			WHERE found.role = 'user' AND ` + member("m")
		}
	} else {
		// OFFSET 0 keeps the planner from turning the per-session reads
		// into one join against every message in the archive.
		hit = `SELECT m.session_id, m.is_sidechain, m.ordinal, m.role
			FROM scoped sc
			CROSS JOIN LATERAL (
				SELECT x.session_id, x.is_sidechain, x.ordinal, x.role
				FROM messages x
				WHERE x.session_id = sc.id AND ` + member("x") + `
				  AND ` + b.ContainsPredicate(termsUnindexedTextPG("x"), terms[anchor]) + `
				OFFSET 0
			) m`
	}
	// Scope classifies whole branches, so filtering hits by it leaves each
	// remaining branch's hits, and the walk between them, intact.
	scope := ""
	switch f.Scope {
	case "top":
		scope = "\n\t\t\tWHERE NOT (h.is_sidechain OR sc.subordinate)"
	case "subordinate":
		scope = "\n\t\t\tWHERE (h.is_sidechain OR sc.subordinate)"
	}

	query := `
		WITH scoped AS MATERIALIZED (
			SELECT id, project, agent, machine,
				COALESCE(display_name, session_name) AS display_name,
				transcript_revision, relationship_type,
				COALESCE(parent_session_id,'') AS parent_session_id,
				COALESCE(ended_at, started_at, created_at) AS sort_ts,
				` + SubordinateSessionSQL("sessions") + ` AS subordinate
			FROM sessions WHERE ` + where + `
		), hit AS MATERIALIZED (
			` + hit + `
		), ordered AS MATERIALIZED (
			SELECT h.session_id, h.is_sidechain, h.ordinal, h.role,
				LAG(h.ordinal) OVER (
					PARTITION BY h.session_id, h.is_sidechain ORDER BY h.ordinal
				) AS prev_hit
			FROM hit h
			JOIN scoped sc ON sc.id = h.session_id` + scope + `
		), started AS MATERIALIZED (
			SELECT DISTINCT session_id, is_sidechain, start_ordinal
			FROM (
				SELECT o.session_id, o.is_sidechain,
					CASE WHEN o.role = 'user' THEN o.ordinal ELSE (
						SELECT u.ordinal FROM messages u
						WHERE u.session_id = o.session_id AND u.is_sidechain = o.is_sidechain
						  AND u.ordinal < o.ordinal AND u.ordinal > COALESCE(o.prev_hit, -9223372036854775808)
						  AND ` + turn("u") + `
						ORDER BY u.ordinal DESC LIMIT 1
					) END AS start_ordinal
				FROM ordered o
				-- OFFSET 0 keeps the lookup from running once for this
				-- filter and again for the select list.
				OFFSET 0
			) found
			WHERE start_ordinal IS NOT NULL
		), candidates AS (
			SELECT st.session_id, st.is_sidechain, st.start_ordinal,
				sc.project, sc.agent, sc.machine, sc.display_name,
				sc.transcript_revision, sc.relationship_type, sc.parent_session_id,
				sc.sort_ts, (st.is_sidechain OR sc.subordinate) AS subordinate
			FROM started st
			JOIN scoped sc ON sc.id = st.session_id
			ORDER BY subordinate ASC, sc.sort_ts DESC NULLS LAST, st.session_id ASC, st.start_ordinal ASC
			OFFSET 0
		), page AS MATERIALIZED (
			SELECT e.*
			FROM (
				SELECT c.*, nx.next_start
				FROM candidates c
				LEFT JOIN LATERAL (
					SELECT u.ordinal AS next_start FROM messages u
					WHERE u.session_id = c.session_id AND u.is_sidechain = c.is_sidechain
					  AND u.ordinal > c.start_ordinal AND ` + turn("u") + `
					ORDER BY u.ordinal LIMIT 1
				) nx ON TRUE
			) e` + checks.String() + `
			ORDER BY e.subordinate ASC, e.sort_ts DESC NULLS LAST, e.session_id ASC, e.start_ordinal ASC
			LIMIT ` + b.Add(f.Limit+1) + ` OFFSET ` + b.Add(f.Cursor) + `
		)
		SELECT p.session_id, p.project, p.agent, p.transcript_revision, 'message', 'user',
			p.start_ordinal, body.ts, body.body, body.end_ordinal,
			p.relationship_type, p.parent_session_id, p.is_sidechain, p.subordinate,
			p.machine, p.display_name
		FROM page p
		CROSS JOIN LATERAL (
			SELECT MIN(m.timestamp) AS ts, MAX(m.ordinal) AS end_ordinal,
				STRING_AGG(` + termsTextPG("m") + `, E'\n' ORDER BY m.ordinal) AS body
			FROM messages m
			WHERE ` + within("m", "p") + ` AND ` + member("m") + `
		) body
		ORDER BY p.subordinate ASC, p.sort_ts DESC NULLS LAST, p.session_id ASC, p.start_ordinal ASC`
	return query, append(scopeArgs, b.Args()...)
}
