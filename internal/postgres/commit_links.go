package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/readbase"
)

func (s *Store) SessionCommitLinks(ctx context.Context, id string) (*annotationdb.SessionCommitList, error) {
	out, err := readbase.SessionCommitLinks(ctx, s.pg, db.PostgresQueryDialect(), true, id)
	if isUndefinedTable(err) || isUndefinedColumn(err) {
		return nil, annotationdb.ErrCommitLinksUnavailable
	}
	return out, err
}

func (s *Store) CommitSessionLinks(ctx context.Context, shas []string, origin string) (*annotationdb.CommitSessionList, error) {
	out, err := readbase.CommitSessionLinks(ctx, s.pg, db.PostgresQueryDialect(), true, shas, origin)
	if isUndefinedTable(err) || isUndefinedColumn(err) {
		return nil, annotationdb.ErrCommitLinksUnavailable
	}
	return out, err
}

func insertCommitLinks(ctx context.Context, exec pgSessionExecer, rows []db.CommitLinkRow, retained bool) error {
	for _, r := range rows {
		l := newPublishedCommitLink(r, retained)
		if _, err := exec.ExecContext(ctx, `INSERT INTO commit_links (session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, l.sessionID, l.sha, l.branch, l.subject, l.repository, l.origin, l.messageOrdinal, l.callIndex, l.toolUseID, l.committedAt, l.turnOrdinal, l.turnText, l.project, l.retained); err != nil {
			return err
		}
	}
	return nil
}

// pushCommitLinks reports whether the published links changed. A trailer can
// arrive without any other session change, and session watchers see it only
// when the caller advances updated_at.
func (s *Sync) pushCommitLinks(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	rows, err := s.local.SessionCommitLinkRows(ctx, id)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errLocalPushRead, err)
	}
	published, err := publishedCommitLinks(ctx, tx, []string{id})
	if err != nil {
		return false, err
	}
	if commitLinksMatch(published[id], rows) {
		return false, nil
	}
	return true, writeCommitLinks(ctx, tx, id, rows)
}

// commitLinksMatch reports whether the published links are exactly the
// archive's rows.
func commitLinksMatch(published map[publishedCommitLink]struct{}, rows []db.CommitLinkRow) bool {
	return len(published) == len(rows) && containsCommitLinks(published, rows)
}

// writeCommitLinks replaces a session's published links with the archive's.
func writeCommitLinks(ctx context.Context, exec pgSessionExecer, id string, rows []db.CommitLinkRow) error {
	if _, err := exec.ExecContext(ctx, "DELETE FROM commit_links WHERE session_id=$1", id); err != nil {
		return err
	}
	return insertCommitLinks(ctx, exec, rows, false)
}

// publishedCommitLink holds every column insertCommitLinks writes.
type publishedCommitLink struct {
	sessionID, sha, branch, subject, repository, origin string
	messageOrdinal, callIndex                           int
	toolUseID, committedAt                              string
	turnOrdinal                                         sql.NullInt64
	turnText, project                                   string
	retained                                            bool
}

func newPublishedCommitLink(r db.CommitLinkRow, retained bool) publishedCommitLink {
	link := publishedCommitLink{
		sessionID: sanitizePG(r.SessionID), sha: sanitizePG(r.SHA),
		branch: sanitizePG(r.Branch), subject: sanitizePG(r.Subject),
		repository: sanitizePG(r.Repository), origin: sanitizePG(r.Origin),
		messageOrdinal: r.MessageOrdinal, callIndex: r.CallIndex,
		toolUseID: sanitizePG(r.ToolUseID), committedAt: sanitizePG(r.CommittedAt),
		turnText: sanitizePG(r.TurnText), project: sanitizePG(r.Project),
		retained: retained,
	}
	if r.TurnOrdinal != nil {
		link.turnOrdinal = sql.NullInt64{Int64: int64(*r.TurnOrdinal), Valid: true}
	}
	return link
}

// publishedCommitLinks reads the published links of each session in ids,
// keyed by session ID.
func publishedCommitLinks(ctx context.Context, tx pgSessionQueryer, ids []string) (map[string]map[publishedCommitLink]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `SELECT session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at,turn_ordinal,turn_text,project,retained FROM commit_links WHERE session_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	published := map[string]map[publishedCommitLink]struct{}{}
	for rows.Next() {
		var l publishedCommitLink
		if err := rows.Scan(&l.sessionID, &l.sha, &l.branch, &l.subject, &l.repository, &l.origin, &l.messageOrdinal, &l.callIndex, &l.toolUseID, &l.committedAt, &l.turnOrdinal, &l.turnText, &l.project, &l.retained); err != nil {
			return nil, err
		}
		if published[l.sessionID] == nil {
			published[l.sessionID] = map[publishedCommitLink]struct{}{}
		}
		published[l.sessionID][l] = struct{}{}
	}
	return published, rows.Err()
}

// containsCommitLinks checks that every live row is already published.
// The primary key makes each row distinct, so equal counts mean equal sets.
func containsCommitLinks(published map[publishedCommitLink]struct{}, rows []db.CommitLinkRow) bool {
	for _, r := range rows {
		if _, ok := published[newPublishedCommitLink(r, false)]; !ok {
			return false
		}
	}
	return true
}

func (s *Sync) replaceRetainedCommitLinks(ctx context.Context) error {
	rows, err := readbase.ScopedRetainedCommitLinks(ctx, s.local, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Drop legacy transcript-derived or abbreviated retained rows while
	// preserving genuine Git trailer rows (call_index = -1) with full SHAs.
	if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links WHERE retained AND (call_index <> -1 OR length(sha) NOT IN (40,64) OR sha !~ '^[0-9a-f]+$')`); err != nil {
		return err
	}
	pgDeletedIDs, err := pgDeletedCommitLinkSessionIDs(ctx, tx)
	if err != nil {
		return err
	}
	if len(pgDeletedIDs) > 0 {
		extra, err := s.local.SessionCommitLinkRowsBySession(ctx, pgDeletedIDs)
		if err != nil {
			return err
		}
		rows = mergeScopedRetainedCommitLinks(rows, extra, s.projects, s.excludeProjects)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM retained_commit_links WHERE source_archive_id=$1", s.archiveID); err != nil {
		return err
	}
	for _, r := range rows {
		l := newPublishedCommitLink(r, true)
		if _, err := tx.ExecContext(ctx, `INSERT INTO retained_commit_links (source_archive_id,session_id,sha,branch,subject,repository,origin,message_ordinal,call_index,tool_use_id,committed_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, s.archiveID, l.sessionID, l.sha, l.branch, l.subject, l.repository, l.origin, l.messageOrdinal, l.callIndex, l.toolUseID, l.committedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func pgDeletedCommitLinkSessionIDs(ctx context.Context, q pgSessionQueryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM (
		SELECT e.id FROM excluded_sessions e
		WHERE NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = e.id)
		UNION
		SELECT c.session_id AS id FROM commit_links c
		WHERE c.retained AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = c.session_id)
	) purged ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func mergeScopedRetainedCommitLinks(
	rows []db.CommitLinkRow,
	extra map[string][]db.CommitLinkRow,
	projects, exclude []string,
) []db.CommitLinkRow {
	type commitLinkKey struct{ sessionID, sha string }
	seen := make(map[commitLinkKey]struct{}, len(rows))
	for _, r := range rows {
		seen[commitLinkKey{r.SessionID, r.SHA}] = struct{}{}
	}
	ids := make([]string, 0, len(extra))
	for id := range extra {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		for _, r := range extra[id] {
			if !db.ProjectMatchesPushScope(r.Project, projects, exclude) {
				continue
			}
			key := commitLinkKey{r.SessionID, r.SHA}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			r.MessageOrdinal = -1
			r.TurnOrdinal = nil
			r.TurnText = ""
			rows = append(rows, r)
		}
	}
	return rows
}
