package db

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/parser"
)

var pushCommandRE = regexp.MustCompile(`(?:^|[\s;&|(/])git\s+(?:` + commitGlobalOption + `\s+)*push(?:$|[\s;&|)'"\x60])`)

func invokesRealPush(command string) bool {
	for _, match := range pushCommandRE.FindAllStringIndex(command, -1) {
		tail := command[match[1]:]
		if end := strings.IndexAny(tail, ";&|\n"); end >= 0 {
			tail = tail[:end]
		}
		if !pushDryRunRE.MatchString(tail) {
			return true
		}
	}
	return false
}

var pushDryRunRE = regexp.MustCompile(`(?:^|\s)(?:--dry-run|-n)(?:$|[\s;&|])`)

func refreshSessionBranchPushesTx(tx transactionQueries, id string, calls []commitCall) error {
	type evidence struct{ host, repo, branch, at string }
	var found []evidence
	pending := map[string]commitCall{}
	for _, call := range calls {
		command := commitCommandText(call.input)
		isPush := invokesRealPush(command)
		outputs, running := callOutput(call.result)
		pollIDs := commitPollIDs(call.input, call.toolName)
		if isPush {
			for _, process := range running {
				if !slices.Contains(pollIDs, process) {
					pending[process] = call
				}
			}
		} else if len(pollIDs) == 0 {
			continue
		}
		singlePoll := !isPush && len(pollIDs) == 1 && (call.toolName != "exec" || len(commitToolCallRE.FindAllStringIndex(call.input, -1)) == 1)
		var singleOwner commitCall
		if singlePoll {
			var ok bool
			if singleOwner, ok = pending[pollIDs[0]]; !ok {
				continue
			}
			delete(pending, pollIDs[0])
			for _, process := range running {
				pending[process] = singleOwner
			}
		}
		for _, output := range outputs {
			owner := call
			if singlePoll {
				owner = singleOwner
			} else if len(pollIDs) > 0 {
				if !isPush && !slices.Contains(pollIDs, output.process) {
					continue
				}
				var ok bool
				if owner, ok = pending[output.process]; !ok {
					continue
				}
			}
			if owner.CommittedAt == "" {
				continue
			}
			for _, target := range parser.PushTargets(output.text) {
				e := evidence{target.Host, target.Repository, target.Branch, owner.CommittedAt}
				if !slices.Contains(found, e) {
					found = append(found, e)
				}
			}
		}
	}
	rows, err := tx.Query(`SELECT host,repo,branch,pushed_at FROM branch_pushes WHERE session_id=?`, id)
	if err != nil {
		return err
	}
	var stale []evidence
	for rows.Next() {
		var e evidence
		if err := rows.Scan(&e.host, &e.repo, &e.branch, &e.at); err != nil {
			rows.Close()
			return err
		}
		if !slices.Contains(found, e) {
			stale = append(stale, e)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range stale {
		if _, err := tx.Exec(`DELETE FROM branch_pushes WHERE session_id=? AND host=? AND repo=? AND branch=? AND pushed_at=?`, id, e.host, e.repo, e.branch, e.at); err != nil {
			return err
		}
	}
	for _, e := range found {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO branch_pushes(session_id,host,repo,branch,pushed_at) VALUES(?,?,?,?,?)`, id, e.host, e.repo, e.branch, e.at); err != nil {
			return err
		}
	}
	return nil
}

func branchPushPRLinksTx(tx transactionQueries, id string) ([]PRLink, error) {
	rows, err := tx.Query(`SELECT pr_links FROM branch_pushes WHERE session_id=? AND pr_links IS NOT NULL ORDER BY pushed_at,host,repo,branch`, id)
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

type BranchPushLookup func(context.Context, string, string, string) ([]gitlog.HeadBranchPR, error)

// ResolveBranchPushes resolves at most limit distinct branch groups.
func (d *DB) ResolveBranchPushes(ctx context.Context, lookup BranchPushLookup, limit int) error {
	rows, err := d.getReader().QueryContext(ctx, `SELECT host,repo,branch FROM branch_pushes WHERE pr_links IS NULL GROUP BY host,repo,branch ORDER BY MIN(attempted_at),host,repo,branch LIMIT ?`, limit)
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
		prs, lookupErr := lookup(ctx, g.host, g.repo, g.branch)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.resolveBranchPushGroup(ctx, g.host, g.repo, g.branch, prs, lookupErr); err != nil {
			return err
		}
		if firstErr == nil && lookupErr != nil {
			firstErr = lookupErr
		}
	}
	return firstErr
}

func (d *DB) resolveBranchPushGroup(ctx context.Context, host, repo, branch string, prs []gitlog.HeadBranchPR, lookupErr error) error {
	tx, err := d.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT session_id,pushed_at FROM branch_pushes WHERE host=? AND repo=? AND branch=? AND pr_links IS NULL`, host, repo, branch)
	if err != nil {
		return err
	}
	type pending struct{ id, at string }
	var pendingRows []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.at); err != nil {
			rows.Close()
			return err
		}
		pendingRows = append(pendingRows, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range pendingRows {
		if lookupErr != nil {
			_, err = tx.ExecContext(ctx, `UPDATE branch_pushes SET attempted_at=? WHERE session_id=? AND host=? AND repo=? AND branch=? AND pushed_at=?`, time.Now().UTC().Format(time.RFC3339Nano), p.id, host, repo, branch, p.at)
		} else {
			var links []PRLink
			at, parseErr := time.Parse(time.RFC3339Nano, p.at)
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
			_, err = tx.ExecContext(ctx, `UPDATE branch_pushes SET pr_links=?,attempted_at=? WHERE session_id=? AND host=? AND repo=? AND branch=? AND pushed_at=?`, EncodePRLinks(links), time.Now().UTC().Format(time.RFC3339Nano), p.id, host, repo, branch, p.at)
			if err == nil {
				err = refreshSessionPromptPRLinksTx(ctx, contextTransaction{ctx: ctx, tx: tx}, p.id)
			}
		}
		if err != nil {
			return fmt.Errorf("resolving branch push: %w", err)
		}
	}
	return tx.Commit()
}

func (d *DB) backfillBranchPushesLocked(ctx context.Context, w *writerHandle) error {
	if d.ArchiveContent() != config.ArchiveContentFull {
		return nil
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var done int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stats WHERE key='branch_pushes_backfill_v1' AND value!=0`).Scan(&done); err != nil {
		return err
	}
	if done != 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM tool_calls WHERE category='Bash' AND input_json LIKE '%git%' AND input_json LIKE '%push%'`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := refreshSessionCommitLinksTx(tx, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats(key,value) VALUES('branch_pushes_backfill_v1',1) ON CONFLICT(key) DO UPDATE SET value=1`); err != nil {
		return err
	}
	return tx.Commit()
}
