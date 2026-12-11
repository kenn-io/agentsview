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
	// AfterSortKey and AfterID resume after that position in the result
	// order, so a caller can page past sessions whose scan failed, even
	// when the session itself has since been deleted. Take both from a
	// returned candidate.
	AfterSortKey string
	AfterID      string
	// ReplaceableVersions, when non-nil, limits the scan to sessions never
	// scanned or stamped with one of these versions. Versions are hashes with
	// no order, so a session stamped with any other version may come from
	// rules newer than this binary; a scan that would replace it skips it.
	ReplaceableVersions []string
	// NewestEndedFirst orders candidates by when they ended, newest first, as
	// Recall extraction does, instead of by start, oldest first. SortKey then
	// holds the end time.
	NewestEndedFirst bool
}

// order returns the sort key, its direction, and the comparison that resumes
// after a position in that order.
func (f SecretScanCandidateFilter) order() (key, dir, after string) {
	if f.NewestEndedFirst {
		return "strftime('%Y-%m-%dT%H:%M:%fZ', ended_at)", "DESC", "<"
	}
	return "COALESCE(NULLIF(started_at, ''), created_at)", "ASC", ">"
}

// SecretScanCandidate is a session to scan with its position in scan order.
type SecretScanCandidate struct {
	ID      string
	SortKey string
}

// SecretScanCandidates returns session IDs needing a secret scan, oldest started
// first unless NewestEndedFirst is set (a stable order for resumable batched
// processing).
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
		pred := "(secrets_rules_version IS NULL OR secrets_rules_version = ''"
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
	orderKey, dir, cmp := f.order()
	if f.AfterSortKey != "" {
		preds = append(preds, "("+orderKey+", id) "+cmp+" (?, ?)")
		args = append(args, f.AfterSortKey, f.AfterID)
	}
	limit := ""
	if f.Limit > 0 {
		limit = " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := db.getReader().QueryContext(ctx,
		"SELECT id, "+orderKey+" FROM sessions WHERE "+strings.Join(preds, " AND ")+
			" ORDER BY "+orderKey+" "+dir+", id "+dir+limit,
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
