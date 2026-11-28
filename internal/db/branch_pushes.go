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

var pushCommandRE = regexp.MustCompile(`(?:^|[\s;&|(/'"\x60])git\s+(?:` + commitGlobalOption + `\s+)*push(?:$|[\s;&|)'"\x60])`)

func refreshSessionBranchPushesTx(tx transactionQueries, id string, calls []commitCall) error {
	type evidence struct{ host, repo, branch, at string }
	var found []evidence
	for _, output := range shellOutputs(calls) {
		call := output.call
		command := commitCommandText(call.input)
		if !pushCommandRE.MatchString(command) || call.CommittedAt == "" {
			continue
		}
		chunks := make([]string, len(output.chunks))
		for i, chunk := range output.chunks {
			chunks[i] = shellOutputPayload(chunk)
		}
		for _, target := range parser.PushTargets(command, strings.Join(chunks, "")) {
			e := evidence{target.Host, target.Repository, target.Branch, call.CommittedAt}
			if !slices.Contains(found, e) {
				found = append(found, e)
			}
		}
	}
	rows, err := tx.Query(`SELECT host,repo,branch,call_at,COALESCE(pr_links,'') FROM branch_pushes WHERE session_id=?`, id)
	if err != nil {
		return err
	}
	var stale []evidence
	removedLinks := false
	for rows.Next() {
		var e evidence
		var links string
		if err := rows.Scan(&e.host, &e.repo, &e.branch, &e.at, &links); err != nil {
			rows.Close()
			return err
		}
		if !slices.Contains(found, e) {
			stale = append(stale, e)
			removedLinks = removedLinks || links != ""
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range stale {
		if _, err := tx.Exec(`DELETE FROM branch_pushes WHERE session_id=? AND host=? AND repo=? AND branch=? AND call_at=?`, id, e.host, e.repo, e.branch, e.at); err != nil {
			return err
		}
	}
	for _, e := range found {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO branch_pushes(session_id,host,repo,branch,call_at) VALUES(?,?,?,?,?)`, id, e.host, e.repo, e.branch, e.at); err != nil {
			return err
		}
	}
	if removedLinks {
		return enqueueArtifactExportTx(tx, id)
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
	rows, err := tx.Query(`SELECT pr_links FROM branch_pushes WHERE session_id=? AND pr_links IS NOT NULL ORDER BY call_at,host,repo,branch`, id)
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
	defer tx.Rollback()
	links, err := branchPushPRLinksTx(contextTransaction{ctx: ctx, tx: tx}, id)
	if err != nil {
		return nil, err
	}
	return links, tx.Commit()
}

type BranchPushLookup func(context.Context, string, string, string, []time.Time) ([]gitlog.HeadBranchPR, error)

type branchPushPending struct{ id, at string }

// ResolveBranchPushes resolves up to 100 due branch groups, oldest first.
func (d *DB) ResolveBranchPushes(ctx context.Context, lookup BranchPushLookup) error {
	cutoff := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	rows, err := d.getReader().QueryContext(ctx, `SELECT host,repo,branch FROM branch_pushes WHERE pr_links IS NULL GROUP BY host,repo,branch HAVING MAX(CASE WHEN attempted_at='' OR attempted_at<=? THEN 1 ELSE 0 END)=1 ORDER BY MIN(COALESCE(NULLIF(attempted_at,''),call_at)),host,repo,branch LIMIT 100`, cutoff)
	if err != nil {
		return err
	}
	type group struct{ host, repo, branch string }
	var groups []group
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.host, &g.repo, &g.branch); err != nil {
			rows.Close()
			return err
		}
		groups = append(groups, g)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var firstErr error
	for _, g := range groups {
		rows, err := d.getReader().QueryContext(ctx, `SELECT session_id,call_at FROM branch_pushes WHERE host=? AND repo=? AND branch=? AND pr_links IS NULL`, g.host, g.repo, g.branch)
		if err != nil {
			return err
		}
		var pending []branchPushPending
		var calls []time.Time
		for rows.Next() {
			var p branchPushPending
			if err := rows.Scan(&p.id, &p.at); err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, p)
			if at, err := time.Parse(time.RFC3339Nano, p.at); err == nil {
				calls = append(calls, at)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		var prs []gitlog.HeadBranchPR
		var lookupErr error
		if len(calls) > 0 {
			prs, lookupErr = lookup(ctx, g.host, g.repo, g.branch, calls)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.resolveBranchPushGroup(ctx, g.host, g.repo, g.branch, pending, prs, lookupErr); err != nil {
			return err
		}
		if firstErr == nil && lookupErr != nil {
			firstErr = lookupErr
		}
	}
	return firstErr
}

func (d *DB) resolveBranchPushGroup(ctx context.Context, host, repo, branch string, pendingRows []branchPushPending, prs []gitlog.HeadBranchPR, lookupErr error) error {
	tx, err := d.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, p := range pendingRows {
		at, parseErr := time.Parse(time.RFC3339Nano, p.at)
		if lookupErr != nil && parseErr == nil {
			_, err = tx.ExecContext(ctx, `UPDATE branch_pushes SET attempted_at=? WHERE session_id=? AND host=? AND repo=? AND branch=? AND call_at=? AND pr_links IS NULL`, time.Now().UTC().Format(time.RFC3339Nano), p.id, host, repo, branch, p.at)
		} else {
			var links []PRLink
			if parseErr == nil {
				for _, pr := range prs {
					if !pr.OpenAt(at) {
						continue
					}
					if link, ok := parser.NewPRLink(pr.URL, pr.Repository, pr.Number); ok {
						links = append(links, link)
					}
				}
			}
			var result sql.Result
			result, err = tx.ExecContext(ctx, `UPDATE branch_pushes SET pr_links=?,attempted_at=? WHERE session_id=? AND host=? AND repo=? AND branch=? AND call_at=? AND pr_links IS NULL`, EncodePRLinks(links), time.Now().UTC().Format(time.RFC3339Nano), p.id, host, repo, branch, p.at)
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
