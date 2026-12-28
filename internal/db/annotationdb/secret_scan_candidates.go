package annotationdb

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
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
	// ReplaceableVersions, when non-nil, limits the scan to sessions never
	// scanned or stamped with one of these versions. Versions are hashes with
	// no order, so a session stamped with any other version may come from
	// rules newer than this binary; a scan that would replace it skips it.
	ReplaceableVersions []string
	// NewestEndedFirst orders candidates by when they ended, newest first, as
	// Recall extraction does, instead of by start, oldest first.
	NewestEndedFirst bool
}

// SecretScanCandidates returns session IDs needing a secret scan, oldest started
// first unless NewestEndedFirst is set (a stable order for resumable batched
// processing).
func (store *Annotation) SecretScanCandidates(
	ctx context.Context, f SecretScanCandidateFilter,
) ([]string, error) {
	preds := []string{"message_count > 0", "deleted_at IS NULL"}
	var args []any
	if f.OnlyStale {
		preds = append(preds, "secrets_rules_version != ?")
		args = append(args, f.CurrentVersion)
	}
	if f.ReplaceableVersions != nil {
		var marks []string
		for _, v := range f.ReplaceableVersions {
			if f.OnlyStale && v == f.CurrentVersion {
				continue
			}
			marks = append(marks, "?")
			args = append(args, v)
		}
		pred := "COALESCE(secrets_rules_version, '') IN (''"
		if len(marks) > 0 {
			pred += "," + strings.Join(marks, ",")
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
		args = append(args, f.EndedBefore.UTC().Format(db.ExtractTimeLayout))
	}
	if scope, scopeArgs := ProjectScopeSQL("project", f.Projects, f.ExcludeProjects); scope != "" {
		preds = append(preds, scope)
		args = append(args, scopeArgs...)
	}
	if f.ExcludeAutomated {
		preds = append(preds, "is_automated = 0")
	}
	order := " ORDER BY COALESCE(NULLIF(started_at, ''), created_at) ASC, id ASC"
	if f.NewestEndedFirst {
		order = " ORDER BY ended_at DESC, id DESC"
	}
	limit := ""
	if f.Limit > 0 {
		limit = " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := store.Reader().QueryContext(ctx,
		"SELECT id FROM sessions WHERE "+strings.Join(preds, " AND ")+order+limit,
		args...)
	if err != nil {
		return nil, fmt.Errorf("secret scan candidates: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan candidate id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
