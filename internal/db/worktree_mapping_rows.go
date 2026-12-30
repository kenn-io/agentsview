package db

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/worktree"
)

const WorktreeMappingLayoutExplicit = worktree.LayoutExplicit

// WorktreeMappingColumns is the select list ScanWorktreeMapping reads.
const WorktreeMappingColumns = `id, machine, path_prefix, layout, project, pattern,
	original_project, enabled, created_at, updated_at`

type WorktreeProjectMapping struct {
	ID              int64  `json:"id"`
	Machine         string `json:"machine"`
	PathPrefix      string `json:"path_prefix"`
	Layout          string `json:"layout"`
	Project         string `json:"project"`
	Pattern         string `json:"pattern"`
	OriginalProject string `json:"original_project"`
	Enabled         bool   `json:"enabled"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

func NormalizedMappingPath(value string) string {
	return worktree.NormalizePath(value)
}

func WorktreePathMatches(prefix string, cwd string) bool {
	prefix = NormalizedMappingPath(prefix)
	cwd = NormalizedMappingPath(cwd)
	if prefix == "" || prefix == "." || cwd == "" || cwd == "." {
		return false
	}
	if cwd == prefix {
		return true
	}
	if strings.HasPrefix(prefix, "//") != strings.HasPrefix(cwd, "//") {
		return false
	}
	if len(prefix) == 2 && prefix[1] == ':' {
		return false
	}
	if prefix == "/" {
		return strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "//")
	}
	return strings.HasPrefix(cwd, strings.TrimSuffix(prefix, "/")+"/")
}

func ScanWorktreeMapping(row RowScanner) (WorktreeProjectMapping, error) {
	var m WorktreeProjectMapping
	var enabled int
	if err := row.Scan(
		&m.ID,
		&m.Machine,
		&m.PathPrefix,
		&m.Layout,
		&m.Project,
		&m.Pattern,
		&m.OriginalProject,
		&enabled,
		&m.CreatedAt,
		&m.UpdatedAt,
	); err != nil {
		return m, err
	}
	if m.Layout == "" {
		m.Layout = WorktreeMappingLayoutExplicit
	}
	m.Enabled = enabled != 0
	return m, nil
}

// ResolveWorktreeProjectFromMappings applies the same longest
// prefix worktree mapping semantics as ResolveWorktreeProjectMapping
// to an already-loaded mapping set. It defensively sorts a copy so
// callers cannot accidentally depend on input order.
func ResolveWorktreeProjectFromMappings(
	mappings []WorktreeProjectMapping,
	cwd string,
	currentProject string,
) (string, bool) {
	mappings = sortedWorktreeProjectMappings(mappings)
	return ResolveWorktreeProjectFromSortedMappings(
		mappings, cwd, currentProject,
	)
}

// ResolveWorktreeProjectFromSortedMappings applies longest-prefix
// semantics to a mapping set already sorted by descending path prefix
// length. Use this in hot paths with mappings loaded by
// ListActiveWorktreeProjectMappings.
func ResolveWorktreeProjectFromSortedMappings(
	mappings []WorktreeProjectMapping,
	cwd string,
	currentProject string,
) (string, bool) {
	for _, mapping := range mappings {
		if !WorktreePathMatches(mapping.PathPrefix, cwd) {
			continue
		}
		if project, ok := ResolveWorktreeProjectFromMapping(
			mapping, cwd, currentProject,
		); ok {
			return project, true
		}
	}
	return currentProject, false
}

func sortedWorktreeProjectMappings(
	mappings []WorktreeProjectMapping,
) []WorktreeProjectMapping {
	sorted := append([]WorktreeProjectMapping(nil), mappings...)
	SortWorktreeProjectMappings(sorted)
	return sorted
}

func SortWorktreeProjectMappings(mappings []WorktreeProjectMapping) {
	sort.SliceStable(mappings, func(i, j int) bool {
		left := mappings[i].PathPrefix
		right := mappings[j].PathPrefix
		if len(left) != len(right) {
			return len(left) > len(right)
		}
		return left < right
	})
}

func ResolveWorktreeProjectFromMapping(
	mapping WorktreeProjectMapping,
	cwd string,
	currentProject string,
) (string, bool) {
	switch mapping.Layout {
	case "", WorktreeMappingLayoutExplicit:
		if mapping.Project == "" {
			return currentProject, false
		}
		return mapping.Project, true
	default:
		if project, ok := worktree.ResolveProject(mapping.PathPrefix, mapping.Layout, mapping.Pattern, cwd); ok {
			return project, true
		}
	}
	return currentProject, false
}

type WorktreeMappingSessionUpdate struct {
	ID             string
	Machine        string
	Cwd            string
	CurrentProject string
	NextProject    string
}

func (db *DB) LoadActiveWorktreeMappings(ctx context.Context, q MessageRowsQuerier, machine string) ([]WorktreeProjectMapping, error) {
	mappings, err := storedActiveWorktreeMappings(ctx, q, machine)
	if err != nil || machine == "" {
		return mappings, err
	}
	return db.MergeConfiguredWorktreeMappings(machine, mappings), nil
}

func storedActiveWorktreeMappings(ctx context.Context, q MessageRowsQuerier, machine string) ([]WorktreeProjectMapping, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT `+WorktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE machine = ? AND enabled = 1
		ORDER BY length(path_prefix) DESC, path_prefix`,
		machine,
	)
	if err != nil {
		return nil, fmt.Errorf("querying active worktree mappings: %w", err)
	}
	return ScanWorktreeMappings(rows)
}

func ScanWorktreeMappings(rows *sql.Rows) ([]WorktreeProjectMapping, error) {
	defer rows.Close()

	mappings := []WorktreeProjectMapping{}
	for rows.Next() {
		mapping, err := ScanWorktreeMapping(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning active worktree mapping: %w", err)
		}
		mappings = append(mappings, mapping)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating active worktree mappings: %w", err)
	}
	return mappings, nil
}

func UpdateSessionProjectTx(
	ctx context.Context,
	tx *sql.Tx,
	update WorktreeMappingSessionUpdate,
	bumpLocalModifiedAt bool,
) (int, error) {
	updateSQL := `
		UPDATE sessions
		SET project = ?
		WHERE id = ?
			AND machine = ?
			AND cwd = ?
			AND project = ?`
	if bumpLocalModifiedAt {
		updateSQL = `
			UPDATE sessions
			SET project = ?,
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ?
				AND machine = ?
				AND cwd = ?
				AND project = ?`
	}
	res, err := tx.ExecContext(ctx, updateSQL,
		update.NextProject,
		update.ID,
		update.Machine,
		update.Cwd,
		update.CurrentProject,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"applying worktree mapping to session %s: %w",
			update.ID,
			err,
		)
	}
	changed, _ := res.RowsAffected()
	return int(changed), nil
}
