package db

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// SecretScanCandidateFilter selects sessions to scan. When OnlyStale is true,
// only sessions whose secrets_rules_version != CurrentVersion are returned
// (resumable backfill); otherwise all sessions matching the project/agent/date
// filters are returned (forced rescan). Sessions with no messages are excluded.
// A non-zero EndedBefore keeps only sessions that ended at or before it.
// Projects and ExcludeProjects limit the scan to or away from exact project
// names, like extraction's own filters.
type SecretScanCandidateFilter struct {
	CurrentVersion  string
	OnlyStale       bool
	Project         string
	Agent           string
	DateFrom        string
	DateTo          string
	EndedBefore     time.Time
	Projects        []string
	ExcludeProjects []string
	// ExcludeAutomated skips automated sessions.
	ExcludeAutomated bool
	// Limit caps the number of IDs returned; zero returns all.
	Limit int
	// AfterID resumes after that session in the result order, so a caller
	// can page past sessions whose scan failed. Without AfterSortKey an
	// unknown ID returns nothing.
	AfterID string
	// AfterSortKey, with AfterID, resumes after that position even when the
	// session itself has since been deleted. Take both from a returned
	// candidate.
	AfterSortKey string
	// ReplaceableVersions, when non-nil, limits the scan to sessions never
	// scanned, stamped with one of these versions, or holding no findings.
	// Versions are hashes with no order, so a session stamped with any other
	// version and holding findings may carry ones from rules newer than this
	// binary; a scan that would replace them skips it. With no findings
	// there is nothing to lose, so an older stamp rescans.
	ReplaceableVersions []string
}

// SecretScanCandidate is a session to scan with its position in scan order.
type SecretScanCandidate struct {
	ID      string
	SortKey string
}

// SecretScanCandidates returns session IDs needing a secret scan, oldest first
// (a stable order for resumable batched processing).
func (db *DB) SecretScanCandidates(
	ctx context.Context, f SecretScanCandidateFilter,
) ([]string, error) {
	rows, err := db.SecretScanCandidateRows(ctx, f)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return ids, nil
}

// SecretScanCandidateRows is SecretScanCandidates with each session's sort
// key, which a caller pages on with AfterSortKey.
func (db *DB) SecretScanCandidateRows(
	ctx context.Context, f SecretScanCandidateFilter,
) ([]SecretScanCandidate, error) {
	preds := []string{"message_count > 0", "deleted_at IS NULL"}
	var args []any
	if f.OnlyStale {
		preds = append(preds, "secrets_rules_version != ?")
		args = append(args, f.CurrentVersion)
	}
	if f.ReplaceableVersions != nil {
		marks := make([]string, len(f.ReplaceableVersions))
		for i, v := range f.ReplaceableVersions {
			marks[i] = "?"
			args = append(args, v)
		}
		pred := "(secrets_rules_version IS NULL OR secrets_rules_version = ''" +
			" OR NOT EXISTS (SELECT 1 FROM secret_findings sf WHERE sf.session_id = sessions.id)"
		if len(marks) > 0 {
			pred += " OR secrets_rules_version IN (" + strings.Join(marks, ",") + ")"
		}
		preds = append(preds, pred+")")
	}
	if f.Project != "" {
		preds = append(preds, "project = ?")
		args = append(args, f.Project)
	}
	if f.Agent != "" {
		preds = append(preds, "agent = ?")
		args = append(args, f.Agent)
	}
	if f.DateFrom != "" {
		preds = append(preds, "date(COALESCE(NULLIF(started_at, ''), created_at)) >= ?")
		args = append(args, f.DateFrom)
	}
	if f.DateTo != "" {
		preds = append(preds, "date(COALESCE(NULLIF(started_at, ''), created_at)) <= ?")
		args = append(args, f.DateTo)
	}
	if !f.EndedBefore.IsZero() {
		// A NULL or empty ended_at yields NULL here and is excluded.
		preds = append(preds, "strftime('%Y-%m-%dT%H:%M:%fZ', ended_at) <= ?")
		args = append(args, f.EndedBefore.UTC().Format(extractTimeLayout))
	}
	if scope, scopeArgs := projectScopeSQL("project", f.Projects, f.ExcludeProjects); scope != "" {
		preds = append(preds, scope)
		args = append(args, scopeArgs...)
	}
	if f.ExcludeAutomated {
		preds = append(preds, "is_automated = 0")
	}
	const orderKey = "COALESCE(NULLIF(started_at, ''), created_at)"
	if f.AfterSortKey != "" {
		preds = append(preds, "("+orderKey+", id) > (?, ?)")
		args = append(args, f.AfterSortKey, f.AfterID)
	} else if f.AfterID != "" {
		preds = append(preds, "("+orderKey+", id) > (SELECT "+orderKey+
			", id FROM sessions WHERE id = ?)")
		args = append(args, f.AfterID)
	}
	limit := ""
	if f.Limit > 0 {
		limit = " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := db.getReader().QueryContext(ctx,
		"SELECT id, "+orderKey+" FROM sessions WHERE "+strings.Join(preds, " AND ")+
			" ORDER BY "+orderKey+" ASC, id ASC"+limit,
		args...)
	if err != nil {
		return nil, fmt.Errorf("secret scan candidates: %w", err)
	}
	defer rows.Close()
	out := make([]SecretScanCandidate, 0)
	for rows.Next() {
		var c SecretScanCandidate
		if err := rows.Scan(&c.ID, &c.SortKey); err != nil {
			return nil, fmt.Errorf("scan candidate id: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
