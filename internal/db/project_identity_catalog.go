package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/worktree"
)

const projectIdentityCatalogSchemaSQL = `
CREATE TABLE IF NOT EXISTS project_identity_repositories (
    machine                TEXT NOT NULL,
    repository_path        TEXT NOT NULL,
    git_remote             TEXT NOT NULL DEFAULT '',
    git_remote_name        TEXT NOT NULL DEFAULT '',
    normalized_remote      TEXT NOT NULL DEFAULT '',
    remote_resolution      TEXT NOT NULL DEFAULT 'unknown',
    remote_candidate_count INTEGER NOT NULL DEFAULT 0,
    observed_at            TEXT NOT NULL,
    PRIMARY KEY (machine, repository_path)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS project_identity_checkout_states (
    machine         TEXT NOT NULL,
    checkout_root   TEXT NOT NULL,
    state           TEXT NOT NULL,
    repository_path TEXT NOT NULL DEFAULT '',
    observed_at     TEXT NOT NULL,
    PRIMARY KEY (machine, checkout_root)
) WITHOUT ROWID;
`

// CheckoutStateKind classifies the latest observed filesystem state of a
// checkout or ephemeral worktree directory.
type CheckoutStateKind string

const (
	CheckoutStateGit     CheckoutStateKind = "git"
	CheckoutStateNonGit  CheckoutStateKind = "non_git"
	CheckoutStateMissing CheckoutStateKind = "missing"
)

// ProjectRepository stores the latest live Git remote state observed for a
// repository on a machine, separate from immutable session snapshots.
type ProjectRepository struct {
	Machine              string
	RepositoryPath       string
	GitRemote            string
	GitRemoteName        string
	NormalizedRemote     string
	RemoteResolution     export.ProjectResolution
	RemoteCandidateCount int
	ObservedAt           time.Time
}

// CheckoutState stores the latest live presence state for a checkout root on a
// machine and, when known, its bound repository path in project_identity_repositories.
type CheckoutState struct {
	Machine        string
	CheckoutRoot   string
	State          CheckoutStateKind
	RepositoryPath string
	ObservedAt     time.Time
}

type cachedCheckoutState struct {
	state CheckoutState
	found bool
}

type cachedProjectRepository struct {
	repo  ProjectRepository
	found bool
}

func canonicalCatalogPath(raw string) string {
	return worktree.NormalizePath(strings.TrimSpace(raw))
}

func isLiveGitObservation(obs export.ProjectIdentityObservation) bool {
	if obs.SourceRecorded || obs.RemoteResolution == export.ProjectResolutionUnknown {
		return false
	}
	return obs.RepositoryPath != "" ||
		obs.WorktreeRelationship == export.WorktreeMain ||
		obs.WorktreeRelationship == export.WorktreeLinked
}

// ListProjectRepositories returns the live repository catalog rows for machine
// (or all machines when machine is empty), ordered by machine and repository path.
func (db *DB) ListProjectRepositories(
	ctx context.Context,
	machine string,
) ([]ProjectRepository, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	machine = strings.TrimSpace(machine)
	var rows *sql.Rows
	var err error
	if machine == "" {
		rows, err = db.getReader().QueryContext(ctx, `
			SELECT machine, repository_path, git_remote, git_remote_name,
				normalized_remote, remote_resolution, remote_candidate_count, observed_at
			FROM project_identity_repositories
			ORDER BY machine, repository_path`)
	} else {
		rows, err = db.getReader().QueryContext(ctx, `
			SELECT machine, repository_path, git_remote, git_remote_name,
				normalized_remote, remote_resolution, remote_candidate_count, observed_at
			FROM project_identity_repositories
			WHERE machine = ?
			ORDER BY repository_path`, machine)
	}
	if err != nil {
		return nil, fmt.Errorf("listing project identity repositories: %w", err)
	}
	defer rows.Close()
	var out []ProjectRepository
	for rows.Next() {
		var repo ProjectRepository
		var obsStr string
		if err := rows.Scan(
			&repo.Machine, &repo.RepositoryPath, &repo.GitRemote, &repo.GitRemoteName,
			&repo.NormalizedRemote, &repo.RemoteResolution, &repo.RemoteCandidateCount,
			&obsStr,
		); err != nil {
			return nil, fmt.Errorf("scanning project identity repository: %w", err)
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, obsStr); parseErr == nil {
			repo.ObservedAt = t
		}
		out = append(out, repo)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating project identity repositories: %w", err)
	}
	return out, nil
}

// GetProjectCheckoutState returns the recorded live checkout state for
// (machine, checkoutRoot), normalizing checkoutRoot to canonical slash form.
func (db *DB) GetProjectCheckoutState(
	ctx context.Context,
	machine, checkoutRoot string,
) (CheckoutState, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	machine = strings.TrimSpace(machine)
	root := canonicalCatalogPath(checkoutRoot)
	if machine == "" || root == "" {
		return CheckoutState{}, false, nil
	}
	return lookupCheckoutState(ctx, db.getReader(), machine, root, nil)
}

func (db *DB) recordProjectIdentityCatalogTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) error {
	if obs.SourceRecorded || obs.Machine == "" {
		return nil
	}
	liveGit := isLiveGitObservation(obs)
	unknownPresence := obs.RemoteResolution == export.ProjectResolutionUnknown &&
		(obs.NonGitPresent || obs.CheckoutMissing)
	if !liveGit && !unknownPresence {
		return nil
	}

	var sessionCwd string
	if obs.SessionID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT cwd FROM sessions WHERE id = ?`, obs.SessionID).Scan(&sessionCwd); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading session cwd for project identity catalog: %w", err)
		}
	}

	if liveGit {
		repoPath := canonicalCatalogPath(cmp.Or(obs.RepositoryPath, obs.RootPath))
		if repoPath != "" {
			if err := upsertProjectRepositoryTx(ctx, tx, ProjectRepository{
				Machine:              obs.Machine,
				RepositoryPath:       repoPath,
				GitRemote:            obs.GitRemote,
				GitRemoteName:        obs.GitRemoteName,
				NormalizedRemote:     obs.NormalizedRemote,
				RemoteResolution:     obs.RemoteResolution,
				RemoteCandidateCount: obs.RemoteCandidateCount,
				ObservedAt:           obs.ObservedAt,
			}); err != nil {
				return err
			}
		}
		roots := liveGitCheckoutRoots(obs.RootPath, sessionCwd)
		for _, root := range roots {
			if err := upsertCheckoutStateTx(ctx, tx, CheckoutState{
				Machine:        obs.Machine,
				CheckoutRoot:   root,
				State:          CheckoutStateGit,
				RepositoryPath: repoPath,
				ObservedAt:     obs.ObservedAt,
			}); err != nil {
				return err
			}
		}
		return nil
	}

	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, obs.Machine)
	if err != nil {
		return fmt.Errorf("loading worktree mappings for checkout catalog: %w", err)
	}
	stateKind := CheckoutStateMissing
	if obs.NonGitPresent {
		stateKind = CheckoutStateNonGit
	}
	roots := unknownCheckoutRoots(obs.RootPath, sessionCwd, mappings)
	for _, root := range roots {
		if err := upsertCheckoutStateTx(ctx, tx, CheckoutState{
			Machine:      obs.Machine,
			CheckoutRoot: root,
			State:        stateKind,
			ObservedAt:   obs.ObservedAt,
		}); err != nil {
			return err
		}
	}
	return nil
}

func liveGitCheckoutRoots(rootPath, sessionCwd string) []string {
	var roots []string
	add := func(p string) {
		p = canonicalCatalogPath(p)
		if p == "" {
			return
		}
		if slices.Contains(roots, p) {
			return
		}
		roots = append(roots, p)
	}
	add(rootPath)
	if known := worktree.MatchKnownLayout(sessionCwd); known.Root != "" {
		add(known.Root)
	}
	return roots
}

func unknownCheckoutRoots(rootPath, sessionCwd string, mappings []WorktreeProjectMapping) []string {
	var roots []string
	add := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		known := worktree.MatchKnownLayout(raw)
		customBound, customExact := mappingCheckoutBoundary(mappings, raw)
		root := exactCheckoutRootForPath(known, customBound, customExact)
		if root == "" {
			root = canonicalCatalogPath(raw)
		}
		if root == "" {
			return
		}
		if slices.Contains(roots, root) {
			return
		}
		roots = append(roots, root)
	}
	add(rootPath)
	add(sessionCwd)
	return roots
}

func upsertProjectRepositoryTx(
	ctx context.Context,
	tx *sql.Tx,
	repo ProjectRepository,
) error {
	repo.Machine = strings.TrimSpace(repo.Machine)
	repo.RepositoryPath = canonicalCatalogPath(repo.RepositoryPath)
	if repo.Machine == "" || repo.RepositoryPath == "" {
		return nil
	}
	var existingObsStr string
	err := tx.QueryRowContext(ctx, `
		SELECT observed_at
		FROM project_identity_repositories
		WHERE machine = ? AND repository_path = ?`,
		repo.Machine, repo.RepositoryPath,
	).Scan(&existingObsStr)
	if err == nil {
		if existingTime, parseErr := time.Parse(time.RFC3339Nano, existingObsStr); parseErr == nil &&
			!repo.ObservedAt.IsZero() && repo.ObservedAt.Before(existingTime) {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("checking project identity repository: %w", err)
	}
	obsAt := repo.ObservedAt.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO project_identity_repositories (
			machine, repository_path, git_remote, git_remote_name,
			normalized_remote, remote_resolution, remote_candidate_count, observed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(machine, repository_path) DO UPDATE SET
			git_remote = excluded.git_remote,
			git_remote_name = excluded.git_remote_name,
			normalized_remote = excluded.normalized_remote,
			remote_resolution = excluded.remote_resolution,
			remote_candidate_count = excluded.remote_candidate_count,
			observed_at = excluded.observed_at`,
		repo.Machine, repo.RepositoryPath, repo.GitRemote, repo.GitRemoteName,
		repo.NormalizedRemote, repo.RemoteResolution, repo.RemoteCandidateCount, obsAt,
	); err != nil {
		return fmt.Errorf("upserting project identity repository: %w", err)
	}
	return nil
}

func upsertCheckoutStateTx(
	ctx context.Context,
	tx *sql.Tx,
	state CheckoutState,
) error {
	state.Machine = strings.TrimSpace(state.Machine)
	state.CheckoutRoot = canonicalCatalogPath(state.CheckoutRoot)
	state.RepositoryPath = canonicalCatalogPath(state.RepositoryPath)
	if state.Machine == "" || state.CheckoutRoot == "" {
		return nil
	}
	var existingStateStr, existingRepo, existingObsStr string
	err := tx.QueryRowContext(ctx, `
		SELECT state, repository_path, observed_at
		FROM project_identity_checkout_states
		WHERE machine = ? AND checkout_root = ?`,
		state.Machine, state.CheckoutRoot,
	).Scan(&existingStateStr, &existingRepo, &existingObsStr)
	if err == nil {
		existingState := CheckoutStateKind(existingStateStr)
		existingTime, parseErr := time.Parse(time.RFC3339Nano, existingObsStr)
		if parseErr == nil && !state.ObservedAt.IsZero() {
			if state.ObservedAt.Before(existingTime) {
				// Preserve an earlier checkout -> repository binding when the
				// newer observation only confirmed the checkout is missing.
				if existingState == CheckoutStateMissing && existingRepo == "" &&
					state.RepositoryPath != "" &&
					(state.State == CheckoutStateGit || state.State == CheckoutStateMissing) {
					if _, err := tx.ExecContext(ctx, `
						UPDATE project_identity_checkout_states
						SET repository_path = ?
						WHERE machine = ? AND checkout_root = ?`,
						state.RepositoryPath, state.Machine, state.CheckoutRoot,
					); err != nil {
						return fmt.Errorf("backfilling checkout repository link: %w", err)
					}
				}
				return nil
			}
			// Keep a positive non-Git observation when a missing check arrives
			// at the exact same timestamp.
			if state.ObservedAt.Equal(existingTime) &&
				existingState == CheckoutStateNonGit &&
				state.State == CheckoutStateMissing {
				return nil
			}
		}
		// A direct git -> missing transition keeps the last repository link so
		// sibling sessions in the deleted worktree still resolve even in
		// multi-repository projects. A non_git observation clears that link.
		if state.State == CheckoutStateMissing && state.RepositoryPath == "" &&
			(existingState == CheckoutStateGit || (existingState == CheckoutStateMissing && existingRepo != "")) {
			state.RepositoryPath = existingRepo
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("checking project identity checkout state: %w", err)
	}
	if state.State == CheckoutStateNonGit {
		state.RepositoryPath = ""
	}
	obsAt := state.ObservedAt.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO project_identity_checkout_states (
			machine, checkout_root, state, repository_path, observed_at
		) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(machine, checkout_root) DO UPDATE SET
			state = excluded.state,
			repository_path = excluded.repository_path,
			observed_at = excluded.observed_at`,
		state.Machine, state.CheckoutRoot, string(state.State), state.RepositoryPath, obsAt,
	); err != nil {
		return fmt.Errorf("upserting project identity checkout state: %w", err)
	}
	return nil
}

func lookupCheckoutState(
	ctx context.Context,
	q sessionExportQuerier,
	machine, exactRoot string,
	cache map[presentCheckoutKey]cachedCheckoutState,
) (CheckoutState, bool, error) {
	key := presentCheckoutKey{machine: machine, exactRoot: exactRoot}
	if cache != nil {
		if cached, ok := cache[key]; ok {
			return cached.state, cached.found, nil
		}
	}
	var state CheckoutState
	var stateStr, obsStr string
	err := q.QueryRowContext(ctx, `
		SELECT state, repository_path, observed_at
		FROM project_identity_checkout_states
		WHERE machine = ? AND checkout_root = ?`,
		machine, exactRoot,
	).Scan(&stateStr, &state.RepositoryPath, &obsStr)
	if errors.Is(err, sql.ErrNoRows) {
		if cache != nil {
			cache[key] = cachedCheckoutState{}
		}
		return CheckoutState{}, false, nil
	}
	if err != nil {
		return CheckoutState{}, false, fmt.Errorf("looking up checkout state: %w", err)
	}
	state.Machine = machine
	state.CheckoutRoot = exactRoot
	state.State = CheckoutStateKind(stateStr)
	if t, parseErr := time.Parse(time.RFC3339Nano, obsStr); parseErr == nil {
		state.ObservedAt = t
	}
	if cache != nil {
		cache[key] = cachedCheckoutState{state: state, found: true}
	}
	return state, true, nil
}

func lookupProjectRepository(
	ctx context.Context,
	q sessionExportQuerier,
	machine, repoPath string,
	cache map[presentCheckoutKey]cachedProjectRepository,
) (ProjectRepository, bool, error) {
	normRepo := canonicalCatalogPath(repoPath)
	if machine == "" || normRepo == "" {
		return ProjectRepository{}, false, nil
	}
	key := presentCheckoutKey{machine: machine, exactRoot: normRepo}
	if cache != nil {
		if cached, ok := cache[key]; ok {
			return cached.repo, cached.found, nil
		}
	}
	var repo ProjectRepository
	var obsStr string
	err := q.QueryRowContext(ctx, `
		SELECT git_remote, git_remote_name, normalized_remote,
			remote_resolution, remote_candidate_count, observed_at
		FROM project_identity_repositories
		WHERE machine = ? AND repository_path = ?`,
		machine, normRepo,
	).Scan(
		&repo.GitRemote, &repo.GitRemoteName, &repo.NormalizedRemote,
		&repo.RemoteResolution, &repo.RemoteCandidateCount, &obsStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		if cache != nil {
			cache[key] = cachedProjectRepository{}
		}
		return ProjectRepository{}, false, nil
	}
	if err != nil {
		return ProjectRepository{}, false, fmt.Errorf("looking up project identity repository: %w", err)
	}
	repo.Machine = machine
	repo.RepositoryPath = normRepo
	if t, parseErr := time.Parse(time.RFC3339Nano, obsStr); parseErr == nil {
		repo.ObservedAt = t
	}
	if cache != nil {
		cache[key] = cachedProjectRepository{repo: repo, found: true}
	}
	return repo, true, nil
}

// seedProjectIdentityCatalogIfEmptyLocked populates the repository and checkout
// state catalogs once from existing session snapshots when upgrading an archive.
func seedProjectIdentityCatalogIfEmptyLocked(ctx context.Context, w *writerHandle) error {
	var hasCatalogRows bool
	if err := w.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM project_identity_repositories LIMIT 1)
		    OR EXISTS(SELECT 1 FROM project_identity_checkout_states LIMIT 1)`).Scan(&hasCatalogRows); err != nil {
		return fmt.Errorf("checking project identity catalog rows: %w", err)
	}
	if hasCatalogRows {
		return nil
	}
	var hasSnapshots bool
	if err := w.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM session_project_identity_snapshots LIMIT 1)`).Scan(&hasSnapshots); err != nil {
		return fmt.Errorf("checking snapshots for catalog seed: %w", err)
	}
	if !hasSnapshots {
		return nil
	}
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning project identity catalog seed: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := seedProjectIdentityCatalogTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// seedProjectIdentityCatalogTx reduces existing live session snapshots into
// project_identity_repositories and project_identity_checkout_states without
// overwriting newer entries already present in either catalog table.
func seedProjectIdentityCatalogTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT snap.machine, snap.root_path, snap.repository_path,
			snap.git_remote, snap.git_remote_name, snap.normalized_remote,
			snap.remote_resolution, snap.remote_candidate_count,
			snap.worktree_relationship, snap.non_git_present, snap.observed_at,
			COALESCE(s.cwd, '')
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE s.deleted_at IS NULL
		  AND snap.recorded_git_remote = ''
		  AND snap.machine != ''`)
	if err != nil {
		return fmt.Errorf("scanning snapshots for project identity catalog seed: %w", err)
	}
	defer rows.Close()

	repos := make(map[presentCheckoutKey]ProjectRepository)
	states := make(map[presentCheckoutKey]CheckoutState)
	mappingsByMachine := make(map[string][]WorktreeProjectMapping)

	for rows.Next() {
		var machine, rootPath, repoPath, gitRemote, gitRemoteName, normalizedRemote string
		var resolution export.ProjectResolution
		var candidates, nonGitInt int
		var relationship export.WorktreeRelationship
		var obsStr, cwd string
		if err := rows.Scan(
			&machine, &rootPath, &repoPath, &gitRemote, &gitRemoteName, &normalizedRemote,
			&resolution, &candidates, &relationship, &nonGitInt, &obsStr, &cwd,
		); err != nil {
			return fmt.Errorf("scanning snapshot for project identity catalog seed: %w", err)
		}
		obsAt, parseErr := time.Parse(time.RFC3339Nano, obsStr)
		if parseErr != nil {
			continue
		}
		obs := export.ProjectIdentityObservation{
			Machine:              machine,
			RootPath:             rootPath,
			RepositoryPath:       repoPath,
			GitRemote:            gitRemote,
			GitRemoteName:        gitRemoteName,
			NormalizedRemote:     normalizedRemote,
			RemoteResolution:     resolution,
			RemoteCandidateCount: candidates,
			WorktreeRelationship: relationship,
			NonGitPresent:        nonGitInt != 0,
			ObservedAt:           obsAt,
		}
		if isLiveGitObservation(obs) {
			normRepo := canonicalCatalogPath(cmp.Or(obs.RepositoryPath, obs.RootPath))
			if normRepo != "" {
				key := presentCheckoutKey{machine: machine, exactRoot: normRepo}
				if prev, ok := repos[key]; !ok || !obsAt.Before(prev.ObservedAt) {
					repos[key] = ProjectRepository{
						Machine:              machine,
						RepositoryPath:       normRepo,
						GitRemote:            gitRemote,
						GitRemoteName:        gitRemoteName,
						NormalizedRemote:     normalizedRemote,
						RemoteResolution:     resolution,
						RemoteCandidateCount: candidates,
						ObservedAt:           obsAt,
					}
				}
			}
			for _, root := range liveGitCheckoutRoots(rootPath, cwd) {
				key := presentCheckoutKey{machine: machine, exactRoot: root}
				if prev, ok := states[key]; !ok || !obsAt.Before(prev.ObservedAt) {
					states[key] = CheckoutState{
						Machine:        machine,
						CheckoutRoot:   root,
						State:          CheckoutStateGit,
						RepositoryPath: normRepo,
						ObservedAt:     obsAt,
					}
				}
			}
			continue
		}
		if resolution == export.ProjectResolutionUnknown && nonGitInt != 0 {
			mappings, ok := mappingsByMachine[machine]
			if !ok {
				var hasMappingsTable bool
				if err := tx.QueryRowContext(ctx,
					`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'worktree_project_mappings')`,
				).Scan(&hasMappingsTable); err != nil {
					return fmt.Errorf("checking worktree_project_mappings for catalog seed: %w", err)
				}
				if hasMappingsTable {
					var loadErr error
					mappings, loadErr = storedActiveWorktreeMappings(ctx, tx, machine)
					if loadErr != nil {
						return loadErr
					}
				}
				mappingsByMachine[machine] = mappings
			}
			for _, root := range unknownCheckoutRoots(rootPath, cwd, mappings) {
				key := presentCheckoutKey{machine: machine, exactRoot: root}
				if prev, ok := states[key]; !ok || !obsAt.Before(prev.ObservedAt) {
					states[key] = CheckoutState{
						Machine:      machine,
						CheckoutRoot: root,
						State:        CheckoutStateNonGit,
						ObservedAt:   obsAt,
					}
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating snapshots for project identity catalog seed: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing snapshots for project identity catalog seed: %w", err)
	}

	for _, repo := range repos {
		if err := upsertProjectRepositoryTx(ctx, tx, repo); err != nil {
			return err
		}
	}
	for _, state := range states {
		if err := upsertCheckoutStateTx(ctx, tx, state); err != nil {
			return err
		}
	}
	return nil
}

// copyProjectIdentityCatalogTx merges repository and checkout catalog rows from
// old_db into main during CopySessionMetadataFrom using timestamp-monotonic upserts.
func copyProjectIdentityCatalogTx(ctx context.Context, tx *sql.Tx) error {
	hadCatalog := false
	if oldDBHasTable(ctx, tx, "project_identity_repositories") {
		hadCatalog = true
		oldRepos, err := readOldProjectRepositoriesTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, repo := range oldRepos {
			if err := upsertProjectRepositoryTx(ctx, tx, repo); err != nil {
				return err
			}
		}
	}

	if oldDBHasTable(ctx, tx, "project_identity_checkout_states") {
		hadCatalog = true
		oldStates, err := readOldProjectCheckoutStatesTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, state := range oldStates {
			if err := upsertCheckoutStateTx(ctx, tx, state); err != nil {
				return err
			}
		}
	}

	if !hadCatalog {
		if err := seedProjectIdentityCatalogTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

func readOldProjectRepositoriesTx(ctx context.Context, tx *sql.Tx) ([]ProjectRepository, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT machine, repository_path, git_remote, git_remote_name,
			normalized_remote, remote_resolution, remote_candidate_count, observed_at
		FROM old_db.project_identity_repositories`)
	if err != nil {
		return nil, fmt.Errorf("reading old project identity repositories: %w", err)
	}
	defer rows.Close()
	var oldRepos []ProjectRepository
	for rows.Next() {
		var repo ProjectRepository
		var obsStr string
		if err := rows.Scan(
			&repo.Machine, &repo.RepositoryPath, &repo.GitRemote, &repo.GitRemoteName,
			&repo.NormalizedRemote, &repo.RemoteResolution, &repo.RemoteCandidateCount, &obsStr,
		); err != nil {
			return nil, fmt.Errorf("scanning old project identity repository: %w", err)
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, obsStr); parseErr == nil {
			repo.ObservedAt = t
		}
		oldRepos = append(oldRepos, repo)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating old project identity repositories: %w", err)
	}
	return oldRepos, nil
}

func readOldProjectCheckoutStatesTx(ctx context.Context, tx *sql.Tx) ([]CheckoutState, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT machine, checkout_root, state, repository_path, observed_at
		FROM old_db.project_identity_checkout_states`)
	if err != nil {
		return nil, fmt.Errorf("reading old project identity checkout states: %w", err)
	}
	defer rows.Close()
	var oldStates []CheckoutState
	for rows.Next() {
		var state CheckoutState
		var stateStr, obsStr string
		if err := rows.Scan(
			&state.Machine, &state.CheckoutRoot, &stateStr, &state.RepositoryPath, &obsStr,
		); err != nil {
			return nil, fmt.Errorf("scanning old project identity checkout state: %w", err)
		}
		state.State = CheckoutStateKind(stateStr)
		if t, parseErr := time.Parse(time.RFC3339Nano, obsStr); parseErr == nil {
			state.ObservedAt = t
		}
		oldStates = append(oldStates, state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating old project identity checkout states: %w", err)
	}
	return oldStates, nil
}
