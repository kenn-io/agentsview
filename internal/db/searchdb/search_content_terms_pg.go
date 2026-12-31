package searchdb

import (
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/searchtext"
)

// BuildTermsSearchSQLPG walks sessions in page order. Number each eligible
// message once within its branch and test each literal across the exchange.
// Keeping the grouping inside LATERAL lets LIMIT stop between sessions and
// avoids a correlated archive-wide text search for every message (#3942).
func BuildTermsSearchSQLPG(f db.ContentSearchFilter, terms []string, dialect db.QueryDialect) (string, []any) {
	where, args := termsScopeSQL(f, dialect)
	b := db.NewQueryBuilder(dialect, len(args))
	tests := make([]string, len(terms))
	for i, term := range terms {
		tests[i] = "BOOL_OR(" + b.ContainsPredicate("body", term) + ")"
	}
	branches := "(VALUES (FALSE), (TRUE))"
	switch f.Scope {
	case "top":
		branches = "(VALUES (FALSE))"
	case "subordinate":
		branches = "(VALUES (TRUE))"
	}
	// A top-level session can contribute to both passes. A child session
	// only contributes to the subordinate pass, including its main branch.
	sub := db.SubordinateSessionSQL("s")
	member := "(m.role IN ('user','assistant') OR (m.role = 'tool' AND m.source_subtype = 'tool_result')) AND NOT m.is_system AND " +
		db.DialoguePredicate("m") + " AND " + PostgresSystemPrefixSQL("m.content", "m.role")
	body := searchtext.PostgresText("COALESCE(m.dialogue_text, m.content)")
	query := `
		WITH page AS MATERIALIZED (
			SELECT s.*, e.*
			FROM (
				SELECT s.id, s.project, s.agent, s.machine, s.transcript_revision,
					s.relationship_type, COALESCE(s.parent_session_id,'') AS parent_session_id,
					COALESCE(s.display_name, s.session_name) AS display_name,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					` + sub + ` AS child, pass.subordinate
				FROM (SELECT * FROM sessions WHERE ` + where + `) s
				CROSS JOIN ` + branches + ` AS pass(subordinate)
				WHERE pass.subordinate OR NOT (` + sub + `)
				ORDER BY pass.subordinate, sort_ts DESC NULLS LAST, s.id
				OFFSET 0
			) s
			CROSS JOIN LATERAL (
				SELECT is_sidechain, start_ordinal, MAX(ordinal) AS end_ordinal, MIN(ts) AS ts
				FROM (
					SELECT m.is_sidechain, m.ordinal, m.timestamp AS ts,
						` + body + ` AS body,
						MAX(CASE WHEN m.role = 'user' THEN m.ordinal END) OVER (
							PARTITION BY m.is_sidechain ORDER BY m.ordinal
							ROWS UNBOUNDED PRECEDING
						) AS start_ordinal
					FROM messages m
					WHERE m.session_id = s.id AND (s.child OR m.is_sidechain = s.subordinate)
						AND ` + member + `
				) tagged
				WHERE start_ordinal IS NOT NULL
				GROUP BY is_sidechain, start_ordinal
				HAVING ` + strings.Join(tests, " AND ") + `
				ORDER BY start_ordinal
			) e
			ORDER BY s.subordinate, s.sort_ts DESC NULLS LAST, s.id, e.start_ordinal
			LIMIT ` + b.Add(f.Limit+1) + ` OFFSET ` + b.Add(f.Cursor) + `
		)
		SELECT p.id, p.project, p.agent, p.transcript_revision, 'message', 'user',
			p.start_ordinal, p.ts, (
				SELECT STRING_AGG(` + body + `, E'\n' ORDER BY m.ordinal)
				FROM messages m WHERE m.session_id = p.id AND m.is_sidechain = p.is_sidechain
					AND m.ordinal BETWEEN p.start_ordinal AND p.end_ordinal AND ` + member + `
			), p.end_ordinal, p.relationship_type, p.parent_session_id, p.is_sidechain,
			p.subordinate, p.machine, p.display_name
		FROM page p
		ORDER BY p.subordinate, p.sort_ts DESC NULLS LAST, p.id, p.start_ordinal`
	return query, append(args, b.Args()...)
}
