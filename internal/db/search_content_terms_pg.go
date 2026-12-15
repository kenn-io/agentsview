package db

import (
	"fmt"
	"strings"
)

// TermsRareHitsPG caps how many messages BuildTermsProbeSQLPG counts per
// term. Terms with more hits than this tie for anchoring.
const TermsRareHitsPG = 5000

// termsScopeScanMaxPG is the most messages in scope that PlanTermsPG scans
// directly when the anchor has more than TermsRareHitsPG hits and so its
// true count is unknown.
const termsScopeScanMaxPG = 50000

// BuildTermsProbeSQLPG renders a PostgreSQL query returning, for each term
// in order, how many messages contain it, counting at most TermsRareHitsPG+1,
// then how many messages the sessions in scope hold. The term counts read
// the trigram index on message text and skip the scope and the eligibility
// checks, so they stay cheap and are upper bounds; a zero means nothing can
// match.
func BuildTermsProbeSQLPG(
	f ContentSearchFilter, terms []string, dialect QueryDialect,
) (string, []any) {
	where, scopeArgs := termsScopeSQL(f, dialect)
	b := NewQueryBuilder(dialect, len(scopeArgs))
	counts := make([]string, len(terms), len(terms)+1)
	for i, term := range terms {
		counts[i] = fmt.Sprintf(`(SELECT COUNT(*) FROM (
			SELECT 1 FROM messages m WHERE %s LIMIT %d) hits)`,
			b.ContainsPredicate(termsTextPG("m"), term), TermsRareHitsPG+1)
	}
	counts = append(counts, "(SELECT COALESCE(SUM(message_count), 0) FROM sessions WHERE "+where+")")
	return "SELECT " + strings.Join(counts, ", "), append(scopeArgs, b.Args()...)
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

// PlanTermsPG anchors on the term with the fewest probe hits, preferring the
// longest term among ties, since a longer literal is usually rarer. It scans
// the scope when that reads fewer messages than the anchor has hits, or when
// the anchor's hits passed the probe's cap and the scope is small. hits ends
// with the scope's message count, as BuildTermsProbeSQLPG returns it. With
// nil hits, as on CockroachDB, which has no trigram index for the probe or
// the anchor to read, it anchors on the longest term and scans the scope.
func PlanTermsPG(terms []string, hits []int64) TermsPlanPG {
	plan := TermsPlanPG{ScanScope: hits == nil}
	for i := 1; i < len(terms); i++ {
		if hits != nil && hits[i] != hits[plan.Anchor] {
			if hits[i] < hits[plan.Anchor] {
				plan.Anchor = i
			}
			continue
		}
		if len(terms[i]) > len(terms[plan.Anchor]) {
			plan.Anchor = i
		}
	}
	if hits != nil {
		scoped, anchorHits := hits[len(terms)], hits[plan.Anchor]
		plan.ScanScope = scoped <= anchorHits ||
			(anchorHits > TermsRareHitsPG && scoped <= termsScopeScanMaxPG)
	}
	return plan
}

func termsTextPG(alias string) string {
	return "COALESCE(" + alias + ".dialogue_text, " + alias + ".content)"
}

// BuildTermsSearchSQLPG renders the PostgreSQL terms query anchored on
// terms[anchor]. It returns the same rows as the SQLite window query
// (buildTermsSearchSQL) without numbering every message of every session that
// holds the terms.
//
// The anchor's messages come from the trigram index, or, when plan.ScanScope
// is set, from reading every message in scope. Each belongs to the
// exchange that starts at the nearest eligible user message at or before it
// on the same session and sidechain branch and ends before the next one, both
// found by walking the primary key from the hit. The candidate exchanges are
// sorted into page order and checked one at a time for the other terms, each
// check scanning only that exchange's messages, until the page is full.
// Bodies are built only for the page.
//
// Every step does bounded work per anchor hit or per checked exchange, so no
// plan choice makes the work grow with the square of a session's length
// (issue #3942). pg_trgm keeps no statistics for ILIKE, so the planner's row
// estimates for these scans can be off by orders of magnitude; the
// materialized steps keep those estimates from choosing the join order.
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
	// The exchange's messages: ordinal upper bounds use COALESCE rather than
	// OR so they stay index conditions on the primary key range.
	within := func(alias, exchange string) string {
		return alias + ".session_id = " + exchange + ".session_id" +
			" AND " + alias + ".is_sidechain = " + exchange + ".is_sidechain" +
			" AND " + alias + ".ordinal >= " + exchange + ".start_ordinal" +
			" AND " + alias + ".ordinal < COALESCE(" + exchange + ".next_start, 2147483647)"
	}

	var checks strings.Builder
	for i, term := range terms {
		if i == anchor {
			continue
		}
		// Appending '' hides the text from the trigram indexes, which
		// would otherwise intersect this exchange's few rows with the
		// term's whole posting list once per exchange.
		fmt.Fprintf(&checks, `
			CROSS JOIN LATERAL (
				SELECT 1 FROM messages x
				WHERE %s AND %s
				  AND (%s || '') %s %s %s
				LIMIT 1
			) has_%d`, within("x", "e"), member("x"), termsTextPG("x"),
			dialect.caseInsensitiveLike, b.Add("%"+EscapeLikePattern(term)+"%"),
			dialect.caseInsensitiveLikeEsc, i)
	}
	// The archive-wide trigram scan keeps the scope out of the scan: with
	// it, an underestimated scope makes the planner intersect each scoped
	// session's rows with the term's whole posting list.
	anchorPattern := b.Add("%" + EscapeLikePattern(terms[anchor]) + "%")
	hit := `SELECT m.session_id, m.is_sidechain, m.ordinal, m.role
			FROM messages m
			WHERE ` + termsTextPG("m") + ` ` + dialect.caseInsensitiveLike + ` ` + anchorPattern + ` ` + dialect.caseInsensitiveLikeEsc + `
			  AND ` + member("m")
	if plan.ScanScope {
		hit = `SELECT m.session_id, m.is_sidechain, m.ordinal, m.role
			FROM scoped sc
			CROSS JOIN LATERAL (
				SELECT x.session_id, x.is_sidechain, x.ordinal, x.role
				FROM messages x
				WHERE x.session_id = sc.id AND ` + member("x") + `
				  AND (` + termsTextPG("x") + ` || '') ` + dialect.caseInsensitiveLike + ` ` +
			anchorPattern + ` ` + dialect.caseInsensitiveLikeEsc + `
			) m`
	}
	scope := ""
	switch f.Scope {
	case "top":
		scope = " AND NOT (st.is_sidechain OR sc.subordinate)"
	case "subordinate":
		scope = " AND (st.is_sidechain OR sc.subordinate)"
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
		), started AS MATERIALIZED (
			SELECT DISTINCT h.session_id, h.is_sidechain,
				CASE WHEN h.role = 'user' THEN h.ordinal ELSE (
					SELECT u.ordinal FROM messages u
					WHERE u.session_id = h.session_id AND u.is_sidechain = h.is_sidechain
					  AND u.ordinal < h.ordinal AND ` + turn("u") + `
					ORDER BY u.ordinal DESC LIMIT 1
				) END AS start_ordinal
			FROM hit h
			JOIN scoped sc ON sc.id = h.session_id
		), candidates AS (
			SELECT st.session_id, st.is_sidechain, st.start_ordinal,
				sc.project, sc.agent, sc.machine, sc.display_name,
				sc.transcript_revision, sc.relationship_type, sc.parent_session_id,
				sc.sort_ts, (st.is_sidechain OR sc.subordinate) AS subordinate
			FROM started st
			JOIN scoped sc ON sc.id = st.session_id
			WHERE st.start_ordinal IS NOT NULL` + scope + `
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
