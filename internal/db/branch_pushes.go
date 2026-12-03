package db

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/parser"
)

var pushCommandRE = regexp.MustCompile(`(?:^|[\s;&|(/'"\x60])git['"]?\s+(?:` + commitGlobalOption + `\s+)*push(?:$|[\s;&|)'"\x60])`)

func refreshSessionBranchPushesTx(tx transactionQueries, id string, calls []commitCall) error {
	type evidence struct{ repo, branch, at string }
	var found []evidence
	for _, output := range shellOutputs(calls) {
		call := output.call
		command := commitCommandText(call.input)
		if _, err := time.Parse(time.RFC3339Nano, call.CommittedAt); !pushCommandRE.MatchString(command) || err != nil {
			continue
		}
		chunks := make([]string, len(output.chunks))
		for i, chunk := range output.chunks {
			chunks[i] = shellOutputPayload(chunk)
		}
		for _, target := range parser.PushTargets(command, strings.Join(chunks, "")) {
			found = append(found, evidence{target.Repository, target.Branch, call.CommittedAt})
		}
	}
	var stale []evidence
	removedLinks := false
	if err := func() error {
		rows, err := tx.Query(`SELECT repo,branch,call_at,COALESCE(pr_links,'') FROM branch_pushes WHERE session_id=?`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e evidence
			var links string
			if err := rows.Scan(&e.repo, &e.branch, &e.at, &links); err != nil {
				return err
			}
			if !slices.Contains(found, e) {
				stale = append(stale, e)
				removedLinks = removedLinks || links != ""
			}
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	for _, e := range stale {
		if _, err := tx.Exec(`DELETE FROM branch_pushes WHERE session_id=? AND repo=? AND branch=? AND call_at=?`, id, e.repo, e.branch, e.at); err != nil {
			return err
		}
	}
	for _, e := range found {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO branch_pushes(session_id,repo,branch,call_at) VALUES(?,?,?,?)`, id, e.repo, e.branch, e.at); err != nil {
			return err
		}
	}
	if removedLinks {
		return enqueueArtifactExportTx(tx, id)
	}
	return nil
}

// restoreBranchPushLinksTx keeps lookup results and attempts from the attached old
// archive for each push evidence key (session, repo, branch, call time) that
// the reparsed archive also holds, then refreshes the affected sessions.
func restoreBranchPushLinksTx(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasColumn(ctx, tx, "branch_pushes", "pr_links") {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `UPDATE main.branch_pushes SET pr_links=o.pr_links,attempted_at=o.attempted_at
FROM old_db.branch_pushes o
LEFT JOIN _codex_page_metadata mapped ON mapped.source_id=o.session_id
  AND NOT EXISTS (SELECT 1 FROM main.sessions WHERE id=o.session_id)
WHERE main.branch_pushes.session_id=COALESCE(mapped.target_id,o.session_id)
  AND main.branch_pushes.repo=o.repo AND main.branch_pushes.branch=o.branch
  AND main.branch_pushes.call_at=o.call_at AND main.branch_pushes.pr_links IS NULL
  AND (o.pr_links IS NOT NULL OR o.attempted_at<>'') RETURNING session_id`)
	if err != nil {
		return fmt.Errorf("restoring push links: %w", err)
	}
	defer rows.Close()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for id := range ids {
		if err := refreshSessionPromptPRLinksTx(ctx, contextTransaction{ctx: ctx, tx: tx}, id); err != nil {
			return fmt.Errorf("refreshing restored push links: %w", err)
		}
	}
	return nil
}

func shellOutputPayload(text string) string {
	if strings.HasPrefix(text, "Chunk ID:") || strings.HasPrefix(text, "Process running with session ID ") || strings.HasPrefix(text, "Process exited with code ") {
		if _, payload, ok := strings.Cut(text, "Final output:\n"); ok {
			return payload
		}
	}
	return text
}

func branchPushPRLinksTx(tx transactionQueries, id string) ([]PRLink, error) {
	rows, err := tx.Query(`SELECT pr_links FROM branch_pushes WHERE session_id=? AND pr_links IS NOT NULL ORDER BY call_at,repo,branch`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lists [][]PRLink
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		lists = append(lists, DecodePRLinks(value))
	}
	return parser.CombinePRLinks(lists...), rows.Err()
}

func (d *DB) SessionBranchPushPRLinks(ctx context.Context, id string) ([]PRLink, error) {
	tx, err := d.getReader().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	links, err := branchPushPRLinksTx(contextTransaction{ctx: ctx, tx: tx}, id)
	if err != nil {
		return nil, err
	}
	return links, tx.Commit()
}

type BranchPushLookup func(context.Context, string, string, []time.Time) ([]gitlog.HeadBranchPR, error)

type branchPushPending struct{ id, at string }

// ResolveBranchPushes resolves up to 100 pending branches, reserving one retry before new pushes.
func (d *DB) ResolveBranchPushes(ctx context.Context, lookup BranchPushLookup) (result error) {
	defer func() {
		if result == nil {
			return
		}
		// Count after a deadline so the error still describes the pending work.
		countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		var waiting, failed int
		err := d.getReader().QueryRowContext(countCtx, `SELECT COUNT(*),COALESCE(SUM(failed),0) FROM
(SELECT MAX(attempted_at<>'') AS failed FROM branch_pushes WHERE pr_links IS NULL GROUP BY repo,branch)`).Scan(&waiting, &failed)
		if err == nil {
			result = fmt.Errorf("%d branches wait for a link, %d have failed a lookup: %w", waiting, failed, result)
		}
	}()
	type group struct{ repo, branch string }
	var groups []group
	if err := func() error {
		rows, err := d.getReader().QueryContext(ctx, `SELECT repo,branch FROM branch_pushes WHERE pr_links IS NULL GROUP BY repo,branch
ORDER BY CASE
    WHEN MIN(attempted_at)<>'' AND ROW_NUMBER() OVER (PARTITION BY MIN(attempted_at)=''
      ORDER BY MIN(attempted_at),repo,branch)=1 THEN 0
    WHEN MIN(attempted_at)='' AND ROW_NUMBER() OVER (PARTITION BY MIN(attempted_at)=''
      ORDER BY MIN(CASE WHEN attempted_at='' THEN call_at END),repo,branch)=1 THEN 1
    WHEN MIN(attempted_at)='' AND ROW_NUMBER() OVER (PARTITION BY MIN(attempted_at)=''
      ORDER BY MAX(CASE WHEN attempted_at='' THEN julianday(call_at) END) DESC,repo,branch)=1 THEN 2
    WHEN MIN(attempted_at)='' THEN 3 ELSE 4 END,
  MIN(CASE WHEN attempted_at='' THEN call_at END),
  MAX(julianday(call_at)) DESC, MIN(attempted_at),repo,branch LIMIT 100`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var g group
			if err := rows.Scan(&g.repo, &g.branch); err != nil {
				return err
			}
			groups = append(groups, g)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	var firstErr error
	for _, g := range groups {
		var pending []branchPushPending
		var calls []time.Time
		if err := func() error {
			rows, err := d.getReader().QueryContext(ctx, `SELECT session_id,call_at FROM branch_pushes WHERE repo=? AND branch=? AND pr_links IS NULL`, g.repo, g.branch)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var p branchPushPending
				if err := rows.Scan(&p.id, &p.at); err != nil {
					return err
				}
				pending = append(pending, p)
				at, _ := time.Parse(time.RFC3339Nano, p.at)
				calls = append(calls, at)
			}
			return rows.Err()
		}(); err != nil {
			return err
		}
		var prs []gitlog.HeadBranchPR
		var lookupErr error
		if len(calls) > 0 {
			prs, lookupErr = lookup(ctx, g.repo, g.branch, calls)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.resolveBranchPushGroup(ctx, g.repo, g.branch, pending, prs, lookupErr); err != nil {
			return err
		}
		if firstErr == nil && lookupErr != nil {
			firstErr = lookupErr
		}
	}
	return firstErr
}

func (d *DB) resolveBranchPushGroup(ctx context.Context, repo, branch string, pendingRows []branchPushPending, prs []gitlog.HeadBranchPR, lookupErr error) error {
	tx, err := d.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range pendingRows {
		at, _ := time.Parse(time.RFC3339Nano, p.at)
		if lookupErr != nil {
			_, err = tx.ExecContext(ctx, `UPDATE branch_pushes SET attempted_at=? WHERE session_id=? AND repo=? AND branch=? AND call_at=? AND pr_links IS NULL`, time.Now().UTC().Format(time.RFC3339Nano), p.id, repo, branch, p.at)
		} else {
			var links []PRLink
			for _, pr := range prs {
				if !pr.OpenAt(at) {
					continue
				}
				if link, ok := parser.NewPRLink(pr.URL, pr.Repository, pr.Number); ok {
					links = append(links, link)
				}
			}
			var result sql.Result
			result, err = tx.ExecContext(ctx, `UPDATE branch_pushes SET pr_links=?,attempted_at=? WHERE session_id=? AND repo=? AND branch=? AND call_at=? AND pr_links IS NULL`, EncodePRLinks(links), time.Now().UTC().Format(time.RFC3339Nano), p.id, repo, branch, p.at)
			var changed int64
			if err == nil {
				changed, err = result.RowsAffected()
			}
			if err == nil && changed > 0 {
				err = refreshSessionPromptPRLinksTx(ctx, contextTransaction{ctx: ctx, tx: tx}, p.id)
			}
			if err == nil && changed > 0 && len(links) > 0 {
				err = enqueueArtifactExportTx(contextTransaction{ctx: ctx, tx: tx}, p.id)
			}
		}
		if err != nil {
			return fmt.Errorf("resolving branch push: %w", err)
		}
	}
	return tx.Commit()
}
