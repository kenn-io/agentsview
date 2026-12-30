package projectdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/worktree"
	"go.kenn.io/kit/fsname"
)

var (
	ErrWorktreeMappingDuplicate = errors.New("worktree mapping already exists")
	ErrWorktreeMappingInvalid   = errors.New("invalid worktree mapping")
)

const (
	WorktreeMappingLayoutRepoDotWorktrees = worktree.LayoutRepoDotWorktrees
	WorktreeMappingLayoutPattern          = worktree.LayoutPattern
)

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
) (db.WorktreeProjectMapping, error) {
	machine = strings.TrimSpace(machine)
	if machine == "" {
		return db.WorktreeProjectMapping{}, fmt.Errorf("%w: machine is required", ErrWorktreeMappingInvalid)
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
	pathPrefix = fsname.UnquoteWindowsPath(strings.TrimSpace(pathPrefix))
	rule, err := (worktree.Rule{PathPrefix: pathPrefix, Layout: layout, Project: project, Pattern: pattern}).Normalize()
	if err != nil {
		return db.WorktreeProjectMapping{}, fmt.Errorf("%w: %w", ErrWorktreeMappingInvalid, err)
	}
	return db.WorktreeProjectMapping{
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

func (store *Project) ListWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) ([]db.WorktreeProjectMapping, error) {
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT `+db.WorktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE machine = ?
		ORDER BY path_prefix`, strings.TrimSpace(machine))
	if err != nil {
		return nil, fmt.Errorf("listing worktree mappings: %w", err)
	}
	defer rows.Close()

	mappings := []db.WorktreeProjectMapping{}
	for rows.Next() {
		m, err := db.ScanWorktreeMapping(rows)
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

func (store *Project) CreateWorktreeProjectMapping(
	ctx context.Context,
	m db.WorktreeProjectMapping,
) (db.WorktreeProjectMapping, error) {
	normalized, err := normalizeWorktreeMapping(
		m.Machine, m.PathPrefix, m.Layout, m.Project, m.Pattern,
	)
	if err != nil {
		return db.WorktreeProjectMapping{}, err
	}
	normalized.OriginalProject = m.OriginalProject

	enabled := 0
	if m.Enabled {
		enabled = 1
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()

	res, err := store.Writer().ExecContext(ctx, `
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
			return db.WorktreeProjectMapping{}, ErrWorktreeMappingDuplicate
		}
		return db.WorktreeProjectMapping{}, fmt.Errorf("creating worktree mapping: %w", err)
	}
	normalized.ID, _ = res.LastInsertId()
	return store.getWorktreeProjectMappingLocked(ctx, normalized.Machine, normalized.ID)
}

func (store *Project) UpdateWorktreeProjectMapping(
	ctx context.Context,
	machine string,
	id int64,
	patch db.WorktreeProjectMapping,
) (db.WorktreeProjectMapping, error) {
	normalized, err := normalizeWorktreeMapping(machine, patch.PathPrefix, patch.Layout, patch.Project, patch.Pattern)
	if err != nil {
		return db.WorktreeProjectMapping{}, err
	}

	enabled := 0
	if patch.Enabled {
		enabled = 1
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()

	res, err := store.Writer().ExecContext(ctx, `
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
			return db.WorktreeProjectMapping{}, ErrWorktreeMappingDuplicate
		}
		return db.WorktreeProjectMapping{}, fmt.Errorf("updating worktree mapping: %w", err)
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return db.WorktreeProjectMapping{}, sql.ErrNoRows
	}
	return store.getWorktreeProjectMappingLocked(ctx, normalized.Machine, id)
}

func (store *Project) DeleteWorktreeProjectMapping(
	ctx context.Context,
	machine string,
	id int64,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	res, err := store.Writer().ExecContext(ctx,
		`DELETE FROM worktree_project_mappings WHERE id = ? AND machine = ?`,
		id,
		strings.TrimSpace(machine),
	)
	if err != nil {
		return fmt.Errorf("deleting worktree mapping: %w", err)
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (store *Project) getWorktreeProjectMappingLocked(
	ctx context.Context,
	machine string,
	id int64,
) (db.WorktreeProjectMapping, error) {
	row := store.Writer().QueryRowContext(ctx, `
		SELECT `+db.WorktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE id = ? AND machine = ?`,
		id,
		machine,
	)
	m, err := db.ScanWorktreeMapping(row)
	if err != nil {
		return db.WorktreeProjectMapping{}, err
	}
	return m, nil
}

// GetWorktreeProjectMapping returns a mapping by its globally unique ID.
func (store *Project) GetWorktreeProjectMapping(
	ctx context.Context,
	id int64,
) (db.WorktreeProjectMapping, error) {
	row := store.Reader().QueryRowContext(ctx, `
		SELECT `+db.WorktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE id = ?`, id)
	return db.ScanWorktreeMapping(row)
}

// ListWorktreeProjectMappingMachines returns every distinct machine represented
// by a live session, a stored mapping, or bound config rules.
func (store *Project) ListWorktreeProjectMappingMachines(
	ctx context.Context,
) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx, `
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
	if configured := store.InstalledWorktreeMappings(); configured != nil && !slices.Contains(machines, configured.Machine) {
		machines = append(machines, configured.Machine)
		slices.Sort(machines)
	}
	return machines, nil
}

// ListActiveWorktreeProjectMappingMachines returns the distinct machines with
// at least one effective mapping. Resync uses this narrower set to avoid
// scanning machines that have no active archive or config rules.
func (store *Project) ListActiveWorktreeProjectMappingMachines(
	ctx context.Context,
) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx, `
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
	if configured := store.InstalledWorktreeMappings(); configured != nil && !slices.Contains(machines, configured.Machine) {
		machines = append(machines, configured.Machine)
		slices.Sort(machines)
	}
	return machines, nil
}

func (store *Project) ResolveWorktreeProjectMapping(
	ctx context.Context,
	machine string,
	cwd string,
	currentProject string,
) (string, bool, error) {
	mappings, err := store.activeWorktreeProjectMappings(ctx, machine)
	if err != nil {
		return currentProject, false, err
	}
	project, ok := db.ResolveWorktreeProjectFromMappings(
		mappings, cwd, currentProject,
	)
	return project, ok, nil
}

// ListActiveWorktreeProjectMappings returns effective enabled archive and
// config rules for a machine with the longest path prefixes first.
func (store *Project) ListActiveWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) ([]db.WorktreeProjectMapping, error) {
	return store.activeWorktreeProjectMappings(ctx, machine)
}

// CopyWorktreeProjectMappingsFrom copies persistent worktree mappings from a
// source DB into this DB. Omit id so source primary keys cannot shadow
// destination rows. UNIQUE(machine, path_prefix) conflicts preserve the
// destination mapping while filling its set-once original project context.
func (store *Project) CopyWorktreeProjectMappingsFrom(ctx context.Context, sourcePath string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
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
		_, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE old_db")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin worktree mapping copy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if db.OldDBHasTable(ctx, tx, "worktree_project_mappings") {
		layoutSelect := "'" + db.WorktreeMappingLayoutExplicit + "'"
		if db.OldDBHasColumn(ctx, tx, "worktree_project_mappings", "layout") {
			layoutSelect = "layout"
		}
		patternSelect := "''"
		if db.OldDBHasColumn(ctx, tx, "worktree_project_mappings", "pattern") {
			patternSelect = "pattern"
		}
		originalProjectSelect := "''"
		if db.OldDBHasColumn(ctx, tx, "worktree_project_mappings", "original_project") {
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

func (store *Project) activeWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) ([]db.WorktreeProjectMapping, error) {
	return store.LoadActiveWorktreeMappings(ctx, store.Reader(), strings.TrimSpace(machine))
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

func (store *Project) loadActiveWorktreeMappingsByMachineTx(
	ctx context.Context,
	tx *sql.Tx,
	machines map[string]bool,
) (map[string][]db.WorktreeProjectMapping, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+db.WorktreeMappingColumns+`
		FROM worktree_project_mappings
		WHERE enabled = 1
		ORDER BY machine, length(path_prefix) DESC, path_prefix`,
	)
	if err != nil {
		return nil, fmt.Errorf("querying active worktree mappings: %w", err)
	}
	mappings, err := db.ScanWorktreeMappings(rows)
	if err != nil {
		return nil, err
	}

	mappingsByMachine := map[string][]db.WorktreeProjectMapping{}
	for _, mapping := range mappings {
		if machines[mapping.Machine] {
			mappingsByMachine[mapping.Machine] = append(
				mappingsByMachine[mapping.Machine],
				mapping,
			)
		}
	}
	if configured := store.InstalledWorktreeMappings(); configured != nil && machines[configured.Machine] {
		machine := configured.Machine
		mappingsByMachine[machine] = store.MergeConfiguredWorktreeMappings(machine, mappingsByMachine[machine])
	}
	return mappingsByMachine, nil
}

func applyMappingToSessionRow(
	mappings []db.WorktreeProjectMapping,
	row worktreeMappingSessionRow,
) (db.WorktreeMappingSessionUpdate, bool, bool) {
	matchCwd := row.matchCwd
	if matchCwd == "" {
		matchCwd = row.cwd
	}
	project, ok := db.ResolveWorktreeProjectFromSortedMappings(mappings, matchCwd, row.project)
	if !ok {
		return db.WorktreeMappingSessionUpdate{}, false, false
	}
	if project == row.project {
		return db.WorktreeMappingSessionUpdate{}, true, false
	}
	return db.WorktreeMappingSessionUpdate{
		ID:             row.id,
		Machine:        row.machine,
		Cwd:            row.cwd,
		CurrentProject: row.project,
		NextProject:    project,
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

func (store *Project) applyMappedSessionProjectTx(
	ctx context.Context, tx *sql.Tx, update db.WorktreeMappingSessionUpdate, bumpLocalModifiedAt bool,
) (int, error) {
	changed, err := db.UpdateSessionProjectTx(ctx, tx, update, bumpLocalModifiedAt)
	if err != nil {
		return 0, err
	}
	if changed > 0 && !store.ExtractProjectAllowed(update.NextProject) {
		// Sync mappings leave local_modified_at unchanged. Retract here so a
		// reconciliation pass between the content commit and the mapping
		// cannot strand generated output behind its watermark.
		if err := db.RetractExtractSessionOutputTx(ctx, tx, update.ID); err != nil {
			return 0, fmt.Errorf("retracting recall output for mapped session %s: %w", update.ID, err)
		}
	}
	return changed, nil
}

func (store *Project) ApplyWorktreeProjectMappings(
	ctx context.Context,
	machine string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return store.applyWorktreeProjectMappings(ctx, machine, true)
}

func (store *Project) ApplyWorktreeProjectMappingsFromSync(
	ctx context.Context,
	machine string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return store.applyWorktreeProjectMappings(ctx, machine, false)
}

func (store *Project) applyWorktreeProjectMappings(
	ctx context.Context,
	machine string,
	bumpLocalModifiedAt bool,
) (ApplyWorktreeProjectMappingsResult, error) {
	machine = strings.TrimSpace(machine)

	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"beginning worktree mapping apply: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	mappings, err := store.LoadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return ApplyWorktreeProjectMappingsResult{}, fmt.Errorf(
			"loading active worktree mappings: %w", err,
		)
	}
	if len(mappings) == 0 {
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
		changed, err := store.applyMappedSessionProjectTx(
			ctx, tx, update, bumpLocalModifiedAt,
		)
		if err != nil {
			return result, err
		}
		result.UpdatedSessions += changed
		if changed > 0 {
			if err := db.ReconcileSessionProjectIdentityAggregatesTx(
				ctx, tx, update.ID,
				[]string{update.CurrentProject, update.NextProject},
			); err != nil {
				return result, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("committing worktree mapping apply: %w", err)
	}
	return result, nil
}

func (store *Project) ApplyWorktreeProjectMappingToSession(
	ctx context.Context,
	machine string,
	sessionID string,
	cwd string,
	currentProject string,
) (bool, error) {
	return store.applyWorktreeProjectMappingToSession(
		ctx, machine, sessionID, cwd, currentProject, true,
	)
}

func (store *Project) ApplyWorktreeProjectMappingToSessionFromSync(
	ctx context.Context,
	machine string,
	sessionID string,
	cwd string,
	currentProject string,
) (bool, error) {
	return store.applyWorktreeProjectMappingToSession(
		ctx, machine, sessionID, cwd, currentProject, false,
	)
}

func (store *Project) applyWorktreeProjectMappingToSession(
	ctx context.Context,
	machine string,
	sessionID string,
	cwd string,
	currentProject string,
	bumpLocalModifiedAt bool,
) (bool, error) {
	if err := store.RequireWritable(); err != nil {
		return false, err
	}
	machine = strings.TrimSpace(machine)
	sessionID = strings.TrimSpace(sessionID)
	if machine == "" || sessionID == "" {
		return false, nil
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf(
			"beginning worktree mapping session apply: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	mappings, err := store.LoadActiveWorktreeMappings(ctx, tx, machine)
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

	changed, err := store.applyMappedSessionProjectTx(
		ctx, tx, evaluation.updates[0], bumpLocalModifiedAt,
	)
	if err != nil {
		return false, err
	}
	if changed > 0 {
		update := evaluation.updates[0]
		if err := db.ReconcileSessionProjectIdentityAggregatesTx(ctx, tx, sessionID, []string{
			update.CurrentProject,
			update.NextProject,
		}); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf(
			"committing worktree mapping session apply: %w", err,
		)
	}
	return changed > 0, nil
}

func (store *Project) ApplyWorktreeProjectMappingsToSessionsByPath(
	ctx context.Context,
	filePath string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return store.applyWorktreeProjectMappingsToSessionsByPath(
		ctx, filePath, true,
	)
}

func (store *Project) ApplyWorktreeProjectMappingsToSessionsByPathFromSync(
	ctx context.Context,
	filePath string,
) (ApplyWorktreeProjectMappingsResult, error) {
	return store.applyWorktreeProjectMappingsToSessionsByPath(
		ctx, filePath, false,
	)
}

func (store *Project) applyWorktreeProjectMappingsToSessionsByPath(
	ctx context.Context,
	filePath string,
	bumpLocalModifiedAt bool,
) (ApplyWorktreeProjectMappingsResult, error) {
	if err := store.RequireWritable(); err != nil {
		return ApplyWorktreeProjectMappingsResult{}, err
	}
	if filePath == "" {
		return ApplyWorktreeProjectMappingsResult{}, nil
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().BeginTx(ctx, nil)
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

	mappingsByMachine, err := store.loadActiveWorktreeMappingsByMachineTx(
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
		return db.ResolveWorktreeProjectFromSortedMappings(
			mappingsByMachine[row.machine], cwd, row.project,
		)
	})

	var result ApplyWorktreeProjectMappingsResult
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
		if !shouldUpdate {
			continue
		}
		changed, err := store.applyMappedSessionProjectTx(
			ctx, tx, update, bumpLocalModifiedAt,
		)
		if err != nil {
			return result, err
		}
		result.UpdatedSessions += changed
		if changed > 0 {
			if err := db.ReconcileSessionProjectIdentityAggregatesTx(
				ctx, tx, update.ID,
				[]string{update.CurrentProject, update.NextProject},
			); err != nil {
				return result, err
			}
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
