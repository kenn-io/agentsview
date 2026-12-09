package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/worktree"
)

var (
	ErrWorktreeMappingDuplicate = errors.New("worktree mapping already exists")
	ErrWorktreeMappingInvalid   = errors.New("invalid worktree mapping")
)

const (
	WorktreeMappingLayoutExplicit         = worktree.LayoutExplicit
	WorktreeMappingLayoutRepoDotWorktrees = worktree.LayoutRepoDotWorktrees
	WorktreeMappingLayoutPattern          = worktree.LayoutPattern
)

// worktreeMappingColumns is the select list scanWorktreeMapping reads.
const worktreeMappingColumns = `id, machine, path_prefix, layout, project, pattern,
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

type ApplyWorktreeProjectMappingsResult struct {
	MatchedSessions int `json:"matched_sessions"`
	UpdatedSessions int `json:"updated_sessions"`
}

func normalizeWorktreeMapping(
	machine string,
	pathPrefix string,
	layout string,
	project string,
	pattern string,
) (WorktreeProjectMapping, error) {
	machine = strings.TrimSpace(machine)
	if machine == "" {
		return WorktreeProjectMapping{}, fmt.Errorf("%w: machine is required", ErrWorktreeMappingInvalid)
	}

	// Existing CRUD clients may send an unused project or pattern when they
	// switch layouts.
	layout = strings.TrimSpace(layout)
	if isDynamicWorktreeLayout(layout) {
		project = ""
	}
	if layout != "" && layout != WorktreeMappingLayoutPattern {
		pattern = ""
	}
	rule, err := (worktree.Rule{PathPrefix: pathPrefix, Layout: layout, Project: project, Pattern: pattern}).Normalize()
	if err != nil {
		return WorktreeProjectMapping{}, fmt.Errorf("%w: %w", ErrWorktreeMappingInvalid, err)
	}
	return WorktreeProjectMapping{
		Machine:    machine,
		PathPrefix: rule.PathPrefix,
		Layout:     rule.Layout,
		Project:    rule.Project,
		Pattern:    rule.Pattern,
	}, nil
}

func isDynamicWorktreeLayout(layout string) bool {
	return worktree.IsDynamicLayout(layout)
}

func normalizedMappingPath(value string) string {
	return worktree.NormalizePath(value)
}

func worktreePathMatches(prefix string, cwd string) bool {
	prefix = normalizedMappingPath(prefix)
	cwd = normalizedMappingPath(cwd)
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

func scanWorktreeMapping(row rowScanner) (WorktreeProjectMapping, error) {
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

func (db *DB) ListWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) ([]WorktreeProjectMapping, error) {
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT `+worktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE machine = ?
		ORDER BY path_prefix`, strings.TrimSpace(machine))
	if err != nil {
		return nil, fmt.Errorf("listing worktree mappings: %w", err)
	}
	defer rows.Close()

	mappings := []WorktreeProjectMapping{}
	for rows.Next() {
		m, err := scanWorktreeMapping(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning worktree mapping: %w", err)
		}
		mappings = append(mappings, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating worktree mappings: %w", err)
	}
	return mappings, nil
}

func (db *DB) CreateWorktreeProjectMapping(
	ctx context.Context,
	m WorktreeProjectMapping,
) (WorktreeProjectMapping, error) {
	normalized, err := normalizeWorktreeMapping(
		m.Machine, m.PathPrefix, m.Layout, m.Project, m.Pattern,
	)
	if err != nil {
		return WorktreeProjectMapping{}, err
	}
	normalized.OriginalProject = m.OriginalProject

	enabled := 0
	if m.Enabled {
		enabled = 1
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return WorktreeProjectMapping{}, fmt.Errorf("beginning worktree mapping create: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var beforeMappings []WorktreeProjectMapping
	if enabled != 0 {
		beforeMappings, err = db.loadActiveWorktreeMappings(ctx, tx, normalized.Machine)
		if err != nil {
			return WorktreeProjectMapping{}, err
		}
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO worktree_project_mappings
			(machine, path_prefix, layout, project, pattern, original_project, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		normalized.Machine,
		normalized.PathPrefix,
		normalized.Layout,
		normalized.Project,
		normalized.Pattern,
		normalized.OriginalProject,
		enabled,
	)
	if err != nil {
		if isSQLiteUniqueConstraint(err) {
			return WorktreeProjectMapping{}, ErrWorktreeMappingDuplicate
		}
		return WorktreeProjectMapping{}, fmt.Errorf("creating worktree mapping: %w", err)
	}
	normalized.ID, _ = res.LastInsertId()
	if enabled != 0 {
		if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(ctx, tx, normalized.Machine); err != nil {
			return WorktreeProjectMapping{}, err
		}
		if err := db.republishMappedProjectSessionsTx(ctx, tx, normalized.Machine, beforeMappings, true); err != nil {
			return WorktreeProjectMapping{}, err
		}
	}
	created, err := getWorktreeProjectMappingTx(ctx, tx, normalized.Machine, normalized.ID)
	if err != nil {
		return WorktreeProjectMapping{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorktreeProjectMapping{}, fmt.Errorf("committing worktree mapping create: %w", err)
	}
	return created, nil
}

func (db *DB) UpdateWorktreeProjectMapping(
	ctx context.Context,
	machine string,
	id int64,
	patch WorktreeProjectMapping,
) (WorktreeProjectMapping, error) {
	normalized, err := normalizeWorktreeMapping(machine, patch.PathPrefix, patch.Layout, patch.Project, patch.Pattern)
	if err != nil {
		return WorktreeProjectMapping{}, err
	}

	enabled := 0
	if patch.Enabled {
		enabled = 1
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return WorktreeProjectMapping{}, fmt.Errorf("beginning worktree mapping update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	beforeMappings, err := db.loadActiveWorktreeMappings(ctx, tx, normalized.Machine)
	if err != nil {
		return WorktreeProjectMapping{}, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE worktree_project_mappings
		SET path_prefix = ?,
			layout = ?,
			project = ?,
			pattern = ?,
			original_project = CASE
				WHEN original_project = '' THEN ?
				ELSE original_project
			END,
			enabled = ?,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND machine = ?`,
		normalized.PathPrefix,
		normalized.Layout,
		normalized.Project,
		normalized.Pattern,
		patch.OriginalProject,
		enabled,
		id,
		normalized.Machine,
	)
	if err != nil {
		if isSQLiteUniqueConstraint(err) {
			return WorktreeProjectMapping{}, ErrWorktreeMappingDuplicate
		}
		return WorktreeProjectMapping{}, fmt.Errorf("updating worktree mapping: %w", err)
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return WorktreeProjectMapping{}, sql.ErrNoRows
	}
	if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(ctx, tx, normalized.Machine); err != nil {
		return WorktreeProjectMapping{}, err
	}
	if err := db.republishMappedProjectSessionsTx(ctx, tx, normalized.Machine, beforeMappings, true); err != nil {
		return WorktreeProjectMapping{}, err
	}
	updated, err := getWorktreeProjectMappingTx(ctx, tx, normalized.Machine, id)
	if err != nil {
		return WorktreeProjectMapping{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorktreeProjectMapping{}, fmt.Errorf("committing worktree mapping update: %w", err)
	}
	return updated, nil
}

func (db *DB) DeleteWorktreeProjectMapping(
	ctx context.Context,
	machine string,
	id int64,
) error {
	trimmedMachine := strings.TrimSpace(machine)

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning worktree mapping delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	beforeMappings, err := db.loadActiveWorktreeMappings(ctx, tx, trimmedMachine)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM worktree_project_mappings WHERE id = ? AND machine = ?`,
		id,
		trimmedMachine,
	)
	if err != nil {
		return fmt.Errorf("deleting worktree mapping: %w", err)
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return sql.ErrNoRows
	}
	if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(ctx, tx, trimmedMachine); err != nil {
		return err
	}
	if err := db.republishMappedProjectSessionsTx(ctx, tx, trimmedMachine, beforeMappings, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing worktree mapping delete: %w", err)
	}
	return nil
}

type conversationSessionChangeTarget struct {
	id      string
	deleted bool
}

func publishConversationSessionChangesTx(
	ctx context.Context,
	tx *sql.Tx,
	changes []conversationSessionChangeTarget,
) error {
	for _, c := range changes {
		var revision int64
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO archive_metadata(key, value)
			VALUES (?, '1')
			ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1
			RETURNING CAST(value AS INTEGER)`,
			conversationRevisionKey,
		).Scan(&revision); err != nil {
			return fmt.Errorf("bumping conversation publication revision: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO conversation_session_changes(session_id, revision, deleted)
			VALUES (?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				revision = excluded.revision,
				deleted = excluded.deleted`,
			c.id, revision, c.deleted,
		); err != nil {
			return fmt.Errorf("republishing mapped session %s: %w", c.id, err)
		}
	}
	return nil
}

// republishMappedProjectSessionsTx records conversation_session_changes entries
// for sessions whose resolveMappedSnapshotProjects export label changed due to
// a worktree mapping edit, preserving stored snapshot source labels.
func (db *DB) republishMappedProjectSessionsTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	beforeMappings []WorktreeProjectMapping,
	compareBefore bool,
) error {
	machine = strings.TrimSpace(machine)
	if machine == "" {
		return nil
	}
	var afterMappings []WorktreeProjectMapping
	var err error
	if compareBefore {
		afterMappings, err = db.loadActiveWorktreeMappings(ctx, tx, machine)
		if err != nil {
			return err
		}
	}
	changed, err := func() ([]conversationSessionChangeTarget, error) {
		rows, qErr := tx.QueryContext(ctx, `
			SELECT s.id, s.project, s.cwd, snap.project, snap.root_path, s.deleted_at IS NOT NULL
			FROM sessions s
			JOIN session_project_identity_snapshots snap ON snap.session_id = s.id
			WHERE s.machine = ?
			  AND snap.remote_resolution = 'resolved'
			  AND snap.git_remote != ''
			  AND snap.project != s.project
			  AND NOT EXISTS (SELECT 1 FROM session_project_assignments a WHERE a.session_id = s.id)
			  AND (EXISTS (SELECT 1 FROM conversation_messages cm WHERE cm.session_id = s.id AND cm.removed = 0)
			    OR EXISTS (SELECT 1 FROM conversation_session_changes cc WHERE cc.session_id = s.id))
			ORDER BY s.id`, machine,
		)
		if qErr != nil {
			return nil, fmt.Errorf("listing mapped sessions to republish: %w", qErr)
		}
		defer rows.Close()
		var out []conversationSessionChangeTarget
		for rows.Next() {
			var id, sessProj, cwd, snapProj, rootPath string
			var deleted bool
			if err := rows.Scan(&id, &sessProj, &cwd, &snapProj, &rootPath, &deleted); err != nil {
				return nil, fmt.Errorf("scanning mapped session to republish: %w", err)
			}
			if compareBefore {
				effective := strings.TrimSpace(sessProj)
				matchPath := strings.TrimSpace(cwd)
				if matchPath == "" {
					matchPath = strings.TrimSpace(rootPath)
				}
				if effective == "" || matchPath == "" {
					continue
				}
				current := strings.TrimSpace(snapProj)
				if current == "" {
					current = effective
				}
				beforeMapped, beforeOK := ResolveWorktreeProjectFromMappings(beforeMappings, matchPath, current)
				afterMapped, afterOK := ResolveWorktreeProjectFromMappings(afterMappings, matchPath, current)
				if (beforeOK && beforeMapped == effective) == (afterOK && afterMapped == effective) {
					continue
				}
			}
			out = append(out, conversationSessionChangeTarget{id: id, deleted: deleted})
		}
		return out, rows.Err()
	}()
	if err != nil || len(changed) == 0 {
		return err
	}
	return publishConversationSessionChangesTx(ctx, tx, changed)
}

func getWorktreeProjectMappingTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	id int64,
) (WorktreeProjectMapping, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT `+worktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE id = ? AND machine = ?`,
		id,
		machine,
	)
	m, err := scanWorktreeMapping(row)
	if err != nil {
		return WorktreeProjectMapping{}, err
	}
	return m, nil
}

// GetWorktreeProjectMapping returns a mapping by its globally unique ID.
func (db *DB) GetWorktreeProjectMapping(
	ctx context.Context,
	id int64,
) (WorktreeProjectMapping, error) {
	row := db.getReader().QueryRowContext(ctx, `
		SELECT `+worktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE id = ?`, id)
	return scanWorktreeMapping(row)
}

// ListWorktreeProjectMappingMachines returns every distinct machine represented
// by a live session, a stored mapping, or bound config rules.
func (db *DB) ListWorktreeProjectMappingMachines(
	ctx context.Context,
) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT machine FROM sessions WHERE deleted_at IS NULL AND machine != ''
		UNION
		SELECT machine FROM worktree_project_mappings WHERE machine != ''
		ORDER BY machine`)
	if err != nil {
		return nil, fmt.Errorf("listing worktree mapping machines: %w", err)
	}
	defer rows.Close()

	machines := []string{}
	for rows.Next() {
		var machine string
		if err := rows.Scan(&machine); err != nil {
			return nil, fmt.Errorf("scanning worktree mapping machine: %w", err)
		}
		machines = append(machines, machine)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating worktree mapping machines: %w", err)
	}
	// Config rules are listed under their machine even before it has sessions.
	if configured := db.installedWorktreeMappings(); configured != nil && !slices.Contains(machines, configured.machine) {
		machines = append(machines, configured.machine)
		slices.Sort(machines)
	}
	return machines, nil
}

// ListActiveWorktreeProjectMappingMachines returns the distinct machines with
// at least one effective mapping. Resync uses this narrower set to avoid
// scanning machines that have no active archive or config rules.
func (db *DB) ListActiveWorktreeProjectMappingMachines(
	ctx context.Context,
) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT DISTINCT machine
		FROM worktree_project_mappings
		WHERE enabled = 1 AND machine != ''
		ORDER BY machine`)
	if err != nil {
		return nil, fmt.Errorf("listing active worktree mapping machines: %w", err)
	}
	defer rows.Close()

	machines := []string{}
	for rows.Next() {
		var machine string
		if err := rows.Scan(&machine); err != nil {
			return nil, fmt.Errorf("scanning active worktree mapping machine: %w", err)
		}
		machines = append(machines, machine)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating active worktree mapping machines: %w", err)
	}
	if configured := db.installedWorktreeMappings(); configured != nil && !slices.Contains(machines, configured.machine) {
		machines = append(machines, configured.machine)
		slices.Sort(machines)
	}
	return machines, nil
}

func (db *DB) ResolveWorktreeProjectMapping(
	ctx context.Context,
	machine string,
	cwd string,
	currentProject string,
) (string, bool, error) {
	mappings, err := db.activeWorktreeProjectMappings(ctx, machine)
	if err != nil {
		return currentProject, false, err
	}
	project, ok := ResolveWorktreeProjectFromMappings(
		mappings, cwd, currentProject,
	)
	return project, ok, nil
}

// ListActiveWorktreeProjectMappings returns effective enabled archive and
// config rules for a machine with the longest path prefixes first.
func (db *DB) ListActiveWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) ([]WorktreeProjectMapping, error) {
	return db.activeWorktreeProjectMappings(ctx, machine)
}

// CopyWorktreeProjectMappingsFrom copies persistent worktree mappings from a
// source DB into this DB. Omit id so source primary keys cannot shadow
// destination rows. UNIQUE(machine, path_prefix) conflicts preserve the
// destination mapping while filling its set-once original project context.
func (db *DB) CopyWorktreeProjectMappingsFrom(ctx context.Context, sourcePath string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	conn, err := db.getWriter().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() {
		_, _ = execWithoutCancel(ctx, conn, "DETACH DATABASE old_db")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin worktree mapping copy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if oldDBHasTable(ctx, tx, "worktree_project_mappings") {
		layoutSelect := "'" + WorktreeMappingLayoutExplicit + "'"
		if oldDBHasColumn(ctx, tx, "worktree_project_mappings", "layout") {
			layoutSelect = "layout"
		}
		patternSelect := "''"
		if oldDBHasColumn(ctx, tx, "worktree_project_mappings", "pattern") {
			patternSelect = "pattern"
		}
		originalProjectSelect := "''"
		if oldDBHasColumn(ctx, tx, "worktree_project_mappings", "original_project") {
			originalProjectSelect = "original_project"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO main.worktree_project_mappings
				(machine, path_prefix, layout, project, pattern, original_project,
				 enabled, created_at, updated_at)
			SELECT machine, replace(path_prefix, char(92), '/'),
				`+layoutSelect+`, project, `+patternSelect+`,
				`+originalProjectSelect+`, enabled, created_at, updated_at
			FROM old_db.worktree_project_mappings
			WHERE TRUE
			ON CONFLICT(machine, path_prefix) DO UPDATE SET
				original_project = CASE
					WHEN worktree_project_mappings.original_project = ''
						THEN excluded.original_project
					ELSE worktree_project_mappings.original_project
				END`); err != nil {
			return fmt.Errorf("copying worktree project mappings: %w", err)
		}
	}

	return tx.Commit()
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
		if !worktreePathMatches(mapping.PathPrefix, cwd) {
			continue
		}
		if project, ok := resolveWorktreeProjectFromMapping(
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
	sortWorktreeProjectMappings(sorted)
	return sorted
}

func sortWorktreeProjectMappings(mappings []WorktreeProjectMapping) {
	sort.SliceStable(mappings, func(i, j int) bool {
		left := mappings[i].PathPrefix
		right := mappings[j].PathPrefix
		if len(left) != len(right) {
			return len(left) > len(right)
		}
		return left < right
	})
}

func (db *DB) activeWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) ([]WorktreeProjectMapping, error) {
	return db.loadActiveWorktreeMappings(ctx, db.getReader(), strings.TrimSpace(machine))
}

func resolveWorktreeProjectFromMapping(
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
		if project, _, ok := worktree.ResolveProjectRoot(mapping.PathPrefix, mapping.Layout, mapping.Pattern, cwd); ok {
			return project, true
		}
	}
	return currentProject, false
}

type worktreeMappingSessionRow struct {
	id       string
	machine  string
	project  string
	cwd      string
	filePath string
	matchCwd string
	assigned bool
}

type worktreeMappingSessionUpdate struct {
	id             string
	machine        string
	cwd            string
	currentProject string
	nextProject    string
}

func (db *DB) loadActiveWorktreeMappings(ctx context.Context, q messageRowsQuerier, machine string) ([]WorktreeProjectMapping, error) {
	mappings, err := storedActiveWorktreeMappings(ctx, q, machine)
	if err != nil || machine == "" {
		return mappings, err
	}
	return db.mergeConfiguredWorktreeMappings(machine, mappings), nil
}

func storedActiveWorktreeMappings(ctx context.Context, q messageRowsQuerier, machine string) ([]WorktreeProjectMapping, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT `+worktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE machine = ? AND enabled = 1
		ORDER BY length(path_prefix) DESC, path_prefix`,
		machine,
	)
	if err != nil {
		return nil, fmt.Errorf("querying active worktree mappings: %w", err)
	}
	return scanWorktreeMappings(rows)
}

func (db *DB) loadActiveWorktreeMappingsByMachineTx(
	ctx context.Context,
	tx *sql.Tx,
	machines map[string]bool,
) (map[string][]WorktreeProjectMapping, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+worktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE enabled = 1
		ORDER BY machine, length(path_prefix) DESC, path_prefix`,
	)
	if err != nil {
		return nil, fmt.Errorf("querying active worktree mappings: %w", err)
	}
	mappings, err := scanWorktreeMappings(rows)
	if err != nil {
		return nil, err
	}

	mappingsByMachine := map[string][]WorktreeProjectMapping{}
	for _, mapping := range mappings {
		if machines[mapping.Machine] {
			mappingsByMachine[mapping.Machine] = append(
				mappingsByMachine[mapping.Machine],
				mapping,
			)
		}
	}
	if configured := db.installedWorktreeMappings(); configured != nil && machines[configured.machine] {
		machine := configured.machine
		mappingsByMachine[machine] = db.mergeConfiguredWorktreeMappings(machine, mappingsByMachine[machine])
	}
	return mappingsByMachine, nil
}

func scanWorktreeMappings(rows *sql.Rows) ([]WorktreeProjectMapping, error) {
	defer rows.Close()

	mappings := []WorktreeProjectMapping{}
	for rows.Next() {
		mapping, err := scanWorktreeMapping(rows)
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

func applyMappingToSessionRow(
	mappings []WorktreeProjectMapping,
	row worktreeMappingSessionRow,
) (worktreeMappingSessionUpdate, bool, bool) {
	matchCwd := row.matchCwd
	if matchCwd == "" {
		matchCwd = row.cwd
	}
	project, ok := ResolveWorktreeProjectFromSortedMappings(mappings, matchCwd, row.project)
	if !ok {
		return worktreeMappingSessionUpdate{}, false, false
	}
	if project == row.project {
		return worktreeMappingSessionUpdate{}, true, false
	}
	return worktreeMappingSessionUpdate{
		id:             row.id,
		machine:        row.machine,
		cwd:            row.cwd,
		currentProject: row.project,
		nextProject:    project,
	}, true, true
}

func applyWorktreeMappingMatchCwdFromSiblings(
	rows []worktreeMappingSessionRow,
	siblingKey func(worktreeMappingSessionRow) string,
	resolveProject func(row worktreeMappingSessionRow, cwd string) (string, bool),
) {
	type siblingCandidate struct {
		cwd     string
		project string
	}
	candidatesBySibling := map[string][]siblingCandidate{}
	unresolvedBySibling := map[string]bool{}
	for _, row := range rows {
		key := siblingKey(row)
		if key == "" || row.cwd == "" {
			continue
		}
		project, ok := resolveProject(row, row.cwd)
		if !ok {
			unresolvedBySibling[key] = true
			continue
		}
		candidates := candidatesBySibling[key]
		alreadySeen := false
		for _, candidate := range candidates {
			if candidate.project == project {
				alreadySeen = true
				break
			}
		}
		if !alreadySeen {
			candidatesBySibling[key] = append(
				candidates, siblingCandidate{cwd: row.cwd, project: project},
			)
		}
	}

	// Only fall back when every non-empty sibling resolves to a mapping and
	// all of them agree on the same project; an unmapped sibling or
	// conflicting projects mean the fallback would be a guess.
	fallbackBySibling := map[string]string{}
	for key, candidates := range candidatesBySibling {
		if len(candidates) == 1 && !unresolvedBySibling[key] {
			fallbackBySibling[key] = candidates[0].cwd
		}
	}

	for i, row := range rows {
		row.matchCwd = row.cwd
		key := siblingKey(row)
		if row.cwd == "" && key != "" {
			row.matchCwd = fallbackBySibling[key]
		}
		rows[i] = row
	}
}

func updateSessionProjectTx(
	ctx context.Context,
	tx *sql.Tx,
	update worktreeMappingSessionUpdate,
	bumpLocalModifiedAt bool,
) (int, error) {
	updateSQL := `
		UPDATE sessions
		SET project = ?
		WHERE id = ?
			AND machine = ?
			AND deleted_at IS NULL
			AND cwd = ?
			AND project = ?`
	if bumpLocalModifiedAt {
		updateSQL = `
			UPDATE sessions
			SET project = ?,
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ?
				AND machine = ?
				AND deleted_at IS NULL
				AND cwd = ?
				AND project = ?`
	}
	res, err := tx.ExecContext(ctx, updateSQL,
		update.nextProject,
		update.id,
		update.machine,
		update.cwd,
		update.currentProject,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"applying worktree mapping to session %s: %w",
			update.id,
			err,
		)
	}
	changed, _ := res.RowsAffected()
	return int(changed), nil
}

func (db *DB) applyMappedSessionProjectTx(
	ctx context.Context, tx *sql.Tx, update worktreeMappingSessionUpdate, bumpLocalModifiedAt bool,
) (int, error) {
	changed, err := updateSessionProjectTx(ctx, tx, update, bumpLocalModifiedAt)
	if err != nil {
		return 0, err
	}
	if changed > 0 && !db.ExtractProjectAllowed(update.nextProject) {
		// Sync mappings leave local_modified_at unchanged. Retract here so a
		// reconciliation pass between the content commit and the mapping
		// cannot strand generated output behind its watermark.
		if err := retractExtractSessionOutputTx(ctx, tx, update.id); err != nil {
			return 0, fmt.Errorf("retracting recall output for mapped session %s: %w", update.id, err)
		}
	}
	return changed, nil
}

// ActiveWorktreeMappingBoundary returns the discovery boundary for the longest
// active worktree mapping (stored or configured) whose full layout and pattern
// match path on machine. For dynamic layouts, it returns the exact matched
// worktree root directory with exactCheckout=true. For explicit prefix rules,
// it returns the rule's path prefix with exactCheckout=false.
func (db *DB) ActiveWorktreeMappingBoundary(
	ctx context.Context,
	machine, path string,
) (string, bool) {
	machine = strings.TrimSpace(machine)
	if machine == "" || strings.TrimSpace(path) == "" {
		return "", false
	}
	mappings, err := db.loadActiveWorktreeMappings(ctx, db.getReader(), machine)
	if err != nil {
		return "", false
	}
	boundary, exact := mappingCheckoutBoundary(mappings, path)
	if boundary == "" {
		return "", false
	}
	return filepath.Clean(filepath.FromSlash(boundary)), exact
}

func mappingCheckoutBoundary(mappings []WorktreeProjectMapping, path string) (string, bool) {
	for _, m := range mappings {
		if !worktreePathMatches(m.PathPrefix, path) {
			continue
		}
		switch m.Layout {
		case "", WorktreeMappingLayoutExplicit:
			if m.Project != "" {
				return normalizedMappingPath(m.PathPrefix), false
			}
		default:
			if _, matchedRoot, ok := worktree.ResolveProjectRoot(m.PathPrefix, m.Layout, m.Pattern, path); ok {
				return normalizedMappingPath(matchedRoot), true
			}
		}
	}
	return "", false
}

func (db *DB) ApplyWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return db.applyWorktreeProjectMappings(ctx, machine, true)
}

func (db *DB) ApplyWorktreeProjectMappingsFromSync(
	ctx context.Context,
	machine string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return db.applyWorktreeProjectMappings(ctx, machine, false)
}

func (db *DB) applyWorktreeProjectMappings(
	ctx context.Context,
	machine string,
	bumpLocalModifiedAt bool,
) (ApplyWorktreeProjectMappingsResult, error) {
	machine = strings.TrimSpace(machine)

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"beginning worktree mapping apply: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"loading active worktree mappings: %w", err,
		)
	}
	if len(mappings) == 0 {
		if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(
			ctx, tx, machine,
		); err != nil {
			return ApplyWorktreeProjectMappingsResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf("committing worktree mapping apply: %w", err)
		}
		return ApplyWorktreeProjectMappingsResult{}, nil
	}

	evaluation, err := evaluateWorktreeMappingsTx(
		ctx, tx, machine, mappings, nil, "",
	)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, err
	}
	result := ApplyWorktreeProjectMappingsResult{
		MatchedSessions: evaluation.matched,
	}
	for _, update := range evaluation.updates {
		changed, err := db.applyMappedSessionProjectTx(
			ctx, tx, update, bumpLocalModifiedAt,
		)
		if err != nil {
			return result, err
		}
		result.UpdatedSessions += changed
		if changed > 0 {
			if err := reconcileSessionProjectIdentityAggregatesTx(
				ctx, tx, update.id,
				[]string{update.currentProject, update.nextProject},
			); err != nil {
				return result, err
			}
		}
	}
	if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(
		ctx, tx, machine,
	); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("committing worktree mapping apply: %w", err)
	}
	return result, nil
}

func (db *DB) ApplyWorktreeProjectMappingToSession(
	ctx context.Context,
	machine string,
	sessionID string,
	cwd string,
	currentProject string,
) (bool, error) {
	return db.applyWorktreeProjectMappingToSession(
		ctx, machine, sessionID, cwd, currentProject, true,
	)
}

func (db *DB) ApplyWorktreeProjectMappingToSessionFromSync(
	ctx context.Context,
	machine string,
	sessionID string,
	cwd string,
	currentProject string,
) (bool, error) {
	return db.applyWorktreeProjectMappingToSession(
		ctx, machine, sessionID, cwd, currentProject, false,
	)
}

func (db *DB) applyWorktreeProjectMappingToSession(
	ctx context.Context,
	machine string,
	sessionID string,
	cwd string,
	currentProject string,
	bumpLocalModifiedAt bool,
) (bool, error) {
	if err := db.requireWritable(); err != nil {
		return false, err
	}
	machine = strings.TrimSpace(machine)
	sessionID = strings.TrimSpace(sessionID)
	if machine == "" || sessionID == "" {
		return false, nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf(
			"beginning worktree mapping session apply: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return false, fmt.Errorf("loading active worktree mappings: %w", err)
	}

	evaluation, err := evaluateWorktreeMappingsTx(
		ctx, tx, machine, mappings, nil, sessionID,
	)
	if err != nil {
		return false, fmt.Errorf(
			"evaluating session %s for worktree mapping apply: %w",
			sessionID,
			err,
		)
	}
	if len(evaluation.updates) == 0 {
		return false, nil
	}

	changed, err := db.applyMappedSessionProjectTx(
		ctx, tx, evaluation.updates[0], bumpLocalModifiedAt,
	)
	if err != nil {
		return false, err
	}
	if changed > 0 {
		update := evaluation.updates[0]
		if err := reconcileSessionProjectIdentityAggregatesTx(ctx, tx, sessionID, []string{
			update.currentProject,
			update.nextProject,
		}); err != nil {
			return false, err
		}
		for _, proj := range []string{update.currentProject, update.nextProject} {
			if err := db.reconcileInheritedWorktreeIdentitiesTx(ctx, tx, proj, machine); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf(
			"committing worktree mapping session apply: %w", err,
		)
	}
	return changed > 0, nil
}

func (db *DB) ApplyWorktreeProjectMappingsToSessionsByPath(
	ctx context.Context,
	filePath string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return db.applyWorktreeProjectMappingsToSessionsByPath(
		ctx, filePath, true,
	)
}

func (db *DB) ApplyWorktreeProjectMappingsToSessionsByPathFromSync(
	ctx context.Context,
	filePath string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return db.applyWorktreeProjectMappingsToSessionsByPath(
		ctx, filePath, false,
	)
}

func (db *DB) applyWorktreeProjectMappingsToSessionsByPath(
	ctx context.Context,
	filePath string,
	bumpLocalModifiedAt bool,
) (ApplyWorktreeProjectMappingsResult, error) {
	if err := db.requireWritable(); err != nil {
		return ApplyWorktreeProjectMappingsResult{}, err
	}
	if filePath == "" {
		return ApplyWorktreeProjectMappingsResult{}, nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"beginning worktree mapping path apply: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, machine, project, cwd, file_path,
			EXISTS (
				SELECT 1 FROM session_project_assignments spa
				WHERE spa.session_id = sessions.id
			)
		FROM sessions
		WHERE file_path = ? AND deleted_at IS NULL`,
		filePath,
	)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"querying sessions for worktree mapping path apply: %w", err,
		)
	}
	defer rows.Close()

	var sessions []worktreeMappingSessionRow
	machines := map[string]bool{}
	for rows.Next() {
		var row worktreeMappingSessionRow
		var rowFilePath sql.NullString
		if err := rows.Scan(
			&row.id, &row.machine, &row.project, &row.cwd, &rowFilePath,
			&row.assigned,
		); err != nil {
			rows.Close()
			return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
				"scanning session for worktree mapping path apply: %w",
				err,
			)
		}
		if rowFilePath.Valid {
			row.filePath = rowFilePath.String
		}
		sessions = append(sessions, row)
		machines[row.machine] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"iterating sessions for worktree mapping path apply: %w",
			err,
		)
	}
	if err := rows.Close(); err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"closing worktree mapping path apply rows: %w", err,
		)
	}
	if len(sessions) == 0 {
		return ApplyWorktreeProjectMappingsResult{}, nil
	}

	mappingsByMachine, err := db.loadActiveWorktreeMappingsByMachineTx(
		ctx, tx, machines,
	)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"loading active worktree mappings: %w", err,
		)
	}

	applyWorktreeMappingMatchCwdFromSiblings(sessions, func(row worktreeMappingSessionRow) string {
		return row.machine + "|" + strings.TrimSpace(row.filePath)
	}, func(row worktreeMappingSessionRow, cwd string) (string, bool) {
		return ResolveWorktreeProjectFromSortedMappings(
			mappingsByMachine[row.machine], cwd, row.project,
		)
	})

	var result ApplyWorktreeProjectMappingsResult
	type machineProject struct{ machine, project string }
	reconcilePairs := map[machineProject]struct{}{}
	for _, session := range sessions {
		if session.assigned {
			continue
		}
		update, matched, shouldUpdate := applyMappingToSessionRow(
			mappingsByMachine[session.machine],
			session,
		)
		if !matched {
			continue
		}
		result.MatchedSessions++
		reconcilePairs[machineProject{session.machine, session.project}] = struct{}{}
		if !shouldUpdate {
			continue
		}
		changed, err := db.applyMappedSessionProjectTx(
			ctx, tx, update, bumpLocalModifiedAt,
		)
		if err != nil {
			return result, err
		}
		result.UpdatedSessions += changed
		if changed > 0 {
			if err := reconcileSessionProjectIdentityAggregatesTx(
				ctx, tx, update.id,
				[]string{update.currentProject, update.nextProject},
			); err != nil {
				return result, err
			}
			reconcilePairs[machineProject{session.machine, update.currentProject}] = struct{}{}
			reconcilePairs[machineProject{session.machine, update.nextProject}] = struct{}{}
		}
	}
	for pair := range reconcilePairs {
		if err := db.reconcileInheritedWorktreeIdentitiesTx(
			ctx, tx, pair.project, pair.machine,
		); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf(
			"committing worktree mapping path apply: %w", err,
		)
	}
	return result, nil
}

func isSQLiteUniqueConstraint(err error) bool {
	sqliteErr, hasSqliteErr := errors.AsType[sqlite3.Error](err)
	return hasSqliteErr &&
		sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique
}
