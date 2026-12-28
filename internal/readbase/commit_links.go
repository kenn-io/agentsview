package readbase

import (
	"context"
	"database/sql"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
)

type CommitLinkQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readCommitLinks(ctx context.Context, q CommitLinkQuerier, retained bool, where, outerWhere string, args ...any) ([]db.CommitLink, error) {
	source := `SELECT session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained, '' AS source_archive_id, CASE WHEN retained THEN 2 ELSE 0 END AS priority FROM commit_links`
	if retained {
		// NULLIF supplies a typed null for both PostgreSQL and ClickHouse.
		source += ` UNION ALL SELECT *, 1 AS priority FROM (SELECT session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,NULLIF(0,0) AS turn_ordinal,'' AS turn_text,'' AS project,TRUE AS retained,source_archive_id FROM retained_commit_links) owned`
	}
	outer := "WHERE rank=1"
	if outerWhere != "" {
		outer += " AND (" + outerWhere + ")"
	}
	rows, err := q.QueryContext(ctx, `SELECT session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,missing,turn_ordinal,turn_text FROM (
 SELECT l.session_id,l.sha,l.branch,l.subject,l.repository,l.origin,l.message_ordinal,l.call_index,l.tool_use_id,l.committed_at,
 (COALESCE(s.id,'')='' OR s.deleted_at IS NOT NULL) AS missing,l.turn_ordinal,l.turn_text,
 ROW_NUMBER() OVER (PARTITION BY l.session_id,l.sha ORDER BY l.priority,l.source_archive_id) AS rank
 FROM (`+source+`) l LEFT JOIN sessions s ON s.id=l.session_id
 WHERE (l.retained OR COALESCE(s.id,'')<>'') AND (NOT l.retained OR COALESCE(s.id,'')='') AND l.call_index=-1 AND length(l.sha) IN (40,64) AND (`+where+`)
 ) ranked `+outer+` ORDER BY session_id,message_ordinal,committed_at,call_index,sha`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := []db.CommitLink{}
	for rows.Next() {
		var l db.CommitLink
		var ordinal sql.NullInt64
		var text string
		if err := rows.Scan(&l.SessionID, &l.SHA, &l.Branch, &l.Subject, &l.Repository, &l.Origin, &l.MessageOrdinal, &l.CallIndex, &l.ToolUseID, &l.CommittedAt, &l.Missing, &ordinal, &text); err != nil {
			return nil, err
		}
		l.Source = "trailer"
		if !l.Missing && ordinal.Valid {
			l.Turn = &db.CommitTurn{Heuristic: true, Ordinal: int(ordinal.Int64), Text: text}
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

func SessionCommitLinks(ctx context.Context, q CommitLinkQuerier, dialect db.QueryDialect, retained bool, id string) (*annotationdb.SessionCommitList, error) {
	b := db.NewQueryBuilder(dialect, 0)
	links, err := readCommitLinks(ctx, q, retained, "l.session_id="+b.Add(id), "", b.Args()...)
	if err != nil {
		return nil, err
	}
	return &annotationdb.SessionCommitList{Commits: links}, nil
}

func CommitSessionLinks(ctx context.Context, q CommitLinkQuerier, dialect db.QueryDialect, retained bool, shas []string, origin string) (*annotationdb.CommitSessionList, error) {
	queries, err := annotationdb.NormalizeCommitSHAs(shas)
	if err != nil {
		return nil, err
	}
	normOrigin, err := annotationdb.NormalizeCommitOrigin(origin)
	if err != nil {
		return nil, err
	}
	out := &annotationdb.CommitSessionList{Commits: make([]annotationdb.CommitSessionMatch, 0, len(queries))}
	b := db.NewQueryBuilder(dialect, 0)
	var predicates []string
	for _, sha := range queries {
		if annotationdb.IsFullCommitSHA(sha) {
			predicates = append(predicates, "l.sha="+b.Add(sha))
		} else {
			predicates = append(predicates, "l.sha LIKE "+b.Add(sha+"%"))
		}
	}
	where := "(" + strings.Join(predicates, " OR ") + ")"
	var outerWhere string
	if normOrigin != "" {
		outerWhere = "origin=" + b.Add(normOrigin)
	}
	links, err := readCommitLinks(ctx, q, retained, where, outerWhere, b.Args()...)
	if err != nil {
		return nil, err
	}
	for _, sha := range queries {
		matches := []db.CommitLink{}
		full := annotationdb.IsFullCommitSHA(sha)
		for _, l := range links {
			if (full && l.SHA == sha) || (!full && strings.HasPrefix(l.SHA, sha)) {
				matches = append(matches, l)
			}
		}
		annotationdb.MarkCommitAmbiguity(matches)
		out.Commits = append(out.Commits, annotationdb.CommitSessionMatch{SHA: sha, Links: matches})
	}
	return out, nil
}

// ScopedRetainedCommitLinks returns the archive's policy-scoped retained snapshot.
func ScopedRetainedCommitLinks(ctx context.Context, local *archivedb.DB, projects, exclude []string) ([]db.CommitLinkRow, error) {
	rows, err := local.RetainedCommitLinkRows(ctx)
	if err != nil {
		return nil, err
	}
	return filterRetainedCommitLinks(rows, projects, exclude), nil
}

func filterRetainedCommitLinks(rows []db.CommitLinkRow, projects, exclude []string) []db.CommitLinkRow {
	out := make([]db.CommitLinkRow, 0, len(rows))
	for _, r := range rows {
		if db.ProjectMatchesPushScope(r.Project, projects, exclude) {
			out = append(out, r)
		}
	}
	return out
}
