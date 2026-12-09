package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/worktree"
)

const projectIdentityCatalogSeededKey = "project_identity_catalog_seeded_v1"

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
    invalidated_at  TEXT NOT NULL DEFAULT '',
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
	InvalidatedAt  time.Time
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

	var sessionProject, sessionCwd string
	if obs.SessionID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT project, cwd FROM sessions WHERE id = ?`, obs.SessionID).Scan(&sessionProject, &sessionCwd); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading session metadata for project identity catalog: %w", err)
		}
	}

	if liveGit {
		repoPath := canonicalCatalogPath(cmp.Or(obs.RepositoryPath, obs.RootPath))
		if repoPath != "" {
			repoChanged, err := upsertProjectRepositoryTx(ctx, tx, ProjectRepository{
				Machine:              obs.Machine,
				RepositoryPath:       repoPath,
				GitRemote:            obs.GitRemote,
				GitRemoteName:        obs.GitRemoteName,
				NormalizedRemote:     obs.NormalizedRemote,
				RemoteResolution:     obs.RemoteResolution,
				RemoteCandidateCount: obs.RemoteCandidateCount,
				ObservedAt:           obs.ObservedAt,
			})
			if err != nil {
				return err
			}
			if repoChanged {
				if err := republishUnknownSessionsForRepositoryChangeTx(
					ctx, tx, obs.Machine, repoPath, obs.Project, sessionProject,
				); err != nil {
					return err
				}
			}
		}
		roots := liveGitCheckoutRoots(obs.RootPath, sessionCwd)
		var mappings []WorktreeProjectMapping
		var mappingsLoaded bool
		for _, root := range roots {
			stateChanged, err := upsertCheckoutStateTx(ctx, tx, CheckoutState{
				Machine:        obs.Machine,
				CheckoutRoot:   root,
				State:          CheckoutStateGit,
				RepositoryPath: repoPath,
				ObservedAt:     obs.ObservedAt,
			})
			if err != nil {
				return err
			}
			if stateChanged {
				if !mappingsLoaded {
					mappings, err = db.loadActiveWorktreeMappings(ctx, tx, obs.Machine)
					if err != nil {
						return fmt.Errorf("loading worktree mappings for checkout republish: %w", err)
					}
					mappingsLoaded = true
				}
				if err := republishUnknownSessionsForCheckoutStateChangeTx(ctx, tx, obs.Machine, root, mappings); err != nil {
					return err
				}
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
		stateChanged, err := upsertCheckoutStateTx(ctx, tx, CheckoutState{
			Machine:      obs.Machine,
			CheckoutRoot: root,
			State:        stateKind,
			ObservedAt:   obs.ObservedAt,
		})
		if err != nil {
			return err
		}
		if stateChanged {
			if err := republishUnknownSessionsForCheckoutStateChangeTx(ctx, tx, obs.Machine, root, mappings); err != nil {
				return err
			}
		}
	}
	return nil
}

func liveGitCheckoutRoots(rootPath, sessionCwd string) []string {
	var roots []string
	canonicalRoot := canonicalCatalogPath(rootPath)
	if canonicalRoot != "" {
		roots = append(roots, canonicalRoot)
	}
	// Only record the known layout root as a symlink alias (e.g. macOS
	// /var/... vs /private/var/...) when canonicalRoot is not nested beneath
	// that layout root and shares the same leaf directory name. This avoids
	// binding an enclosing temporary worktree to an independent nested repo.
	if known := worktree.MatchKnownLayout(sessionCwd); known.Root != "" &&
		known.Root != canonicalRoot &&
		(canonicalRoot == "" ||
			(!worktree.PathWithinRoot(canonicalRoot, known.Root) &&
				path.Base(known.Root) == path.Base(canonicalRoot))) {
		roots = append(roots, known.Root)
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
) (bool, error) {
	repo.Machine = strings.TrimSpace(repo.Machine)
	repo.RepositoryPath = canonicalCatalogPath(repo.RepositoryPath)
	if repo.Machine == "" || repo.RepositoryPath == "" {
		return false, nil
	}
	var existingRemote, existingNormalized, existingObsStr string
	var existingResolution export.ProjectResolution
	existed := false
	err := tx.QueryRowContext(ctx, `
		SELECT git_remote, normalized_remote, remote_resolution, observed_at
		FROM project_identity_repositories
		WHERE machine = ? AND repository_path = ?`,
		repo.Machine, repo.RepositoryPath,
	).Scan(&existingRemote, &existingNormalized, &existingResolution, &existingObsStr)
	if err == nil {
		existed = true
		if existingTime, parseErr := time.Parse(time.RFC3339Nano, existingObsStr); parseErr == nil &&
			!repo.ObservedAt.IsZero() && repo.ObservedAt.Before(existingTime) {
			return false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("checking project identity repository: %w", err)
	}
	changed := !existed ||
		existingRemote != repo.GitRemote ||
		existingNormalized != repo.NormalizedRemote ||
		existingResolution != repo.RemoteResolution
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
		return false, fmt.Errorf("upserting project identity repository: %w", err)
	}
	return changed, nil
}

func upsertCheckoutStateTx(
	ctx context.Context,
	tx *sql.Tx,
	state CheckoutState,
) (bool, error) {
	state.Machine = strings.TrimSpace(state.Machine)
	state.CheckoutRoot = canonicalCatalogPath(state.CheckoutRoot)
	state.RepositoryPath = canonicalCatalogPath(state.RepositoryPath)
	if state.Machine == "" || state.CheckoutRoot == "" {
		return false, nil
	}
	var existingStateStr, existingRepo, existingInvStr, existingObsStr string
	existed := false
	err := tx.QueryRowContext(ctx, `
		SELECT state, repository_path, invalidated_at, observed_at
		FROM project_identity_checkout_states
		WHERE machine = ? AND checkout_root = ?`,
		state.Machine, state.CheckoutRoot,
	).Scan(&existingStateStr, &existingRepo, &existingInvStr, &existingObsStr)
	var existingState CheckoutStateKind
	var existingInvTime time.Time
	if existingInvStr != "" {
		if t, parseErr := time.Parse(time.RFC3339Nano, existingInvStr); parseErr == nil {
			existingInvTime = t
		}
	}
	if err == nil {
		existed = true
		existingState = CheckoutStateKind(existingStateStr)
		existingTime, parseErr := time.Parse(time.RFC3339Nano, existingObsStr)
		if parseErr == nil && !state.ObservedAt.IsZero() {
			if state.ObservedAt.Before(existingTime) {
				// Preserve an earlier checkout -> repository binding only when
				// the newer observation confirmed missing and no non-Git
				// invalidation intervened at or after the historical Git time.
				if existingState == CheckoutStateMissing && existingRepo == "" &&
					state.RepositoryPath != "" &&
					(state.State == CheckoutStateGit || state.State == CheckoutStateMissing) &&
					(existingInvTime.IsZero() || state.ObservedAt.After(existingInvTime)) {
					if _, err := tx.ExecContext(ctx, `
						UPDATE project_identity_checkout_states
						SET repository_path = ?
						WHERE machine = ? AND checkout_root = ?`,
						state.RepositoryPath, state.Machine, state.CheckoutRoot,
					); err != nil {
						return false, fmt.Errorf("backfilling checkout repository link: %w", err)
					}
					return true, nil
				}
				return false, nil
			}
			// Keep a positive non-Git observation when a missing check arrives
			// at the exact same timestamp.
			if state.ObservedAt.Equal(existingTime) &&
				existingState == CheckoutStateNonGit &&
				state.State == CheckoutStateMissing {
				return false, nil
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
		return false, fmt.Errorf("checking project identity checkout state: %w", err)
	}
	invTime := existingInvTime
	if !state.InvalidatedAt.IsZero() && state.InvalidatedAt.After(invTime) {
		invTime = state.InvalidatedAt
	}
	if state.State == CheckoutStateNonGit {
		state.RepositoryPath = ""
		if !state.ObservedAt.IsZero() && state.ObservedAt.After(invTime) {
			invTime = state.ObservedAt
		}
	}
	invStr := ""
	if !invTime.IsZero() {
		invStr = invTime.UTC().Format(time.RFC3339Nano)
	}
	changed := !existed || existingState != state.State || existingRepo != state.RepositoryPath
	obsAt := state.ObservedAt.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO project_identity_checkout_states (
			machine, checkout_root, state, repository_path, invalidated_at, observed_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(machine, checkout_root) DO UPDATE SET
			state = excluded.state,
			repository_path = excluded.repository_path,
			invalidated_at = excluded.invalidated_at,
			observed_at = excluded.observed_at`,
		state.Machine, state.CheckoutRoot, string(state.State), state.RepositoryPath, invStr, obsAt,
	); err != nil {
		return false, fmt.Errorf("upserting project identity checkout state: %w", err)
	}
	return changed, nil
}

// republishUnknownSessionsForRepositoryChangeTx publishes conversation session
// revisions for unknown sessions whose read-time exported identity can change
// when a repository's remote or resolution changes on machine.
func republishUnknownSessionsForRepositoryChangeTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, repoPath string,
	seedProjects ...string,
) error {
	active, err := conversationExportActiveTx(contextTransaction{ctx: ctx, tx: tx})
	if err != nil || !active {
		return err
	}
	affectedProjects := make(map[string]bool)
	for _, p := range seedProjects {
		if p = strings.TrimSpace(p); p != "" {
			affectedProjects[p] = true
		}
	}
	boundRoots := make(map[string]bool)
	if err := collectRepositoryDependentScopeTx(ctx, tx, machine, repoPath, affectedProjects, boundRoots); err != nil {
		return err
	}
	if len(affectedProjects) == 0 && len(boundRoots) == 0 {
		return nil
	}
	targets, err := listUnknownConversationSessionsForRepoScopeTx(ctx, tx, machine, affectedProjects, boundRoots)
	if err != nil || len(targets) == 0 {
		return err
	}
	return publishConversationSessionChangesTx(ctx, tx, targets)
}

func republishUnknownSessionsForProjectsTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	projects []string,
) error {
	active, err := conversationExportActiveTx(contextTransaction{ctx: ctx, tx: tx})
	if err != nil || !active {
		return err
	}
	affected := make(map[string]bool, len(projects))
	for _, p := range projects {
		if p = strings.TrimSpace(p); p != "" {
			affected[p] = true
		}
	}
	if len(affected) == 0 {
		return nil
	}
	targets, err := listUnknownConversationSessionsForRepoScopeTx(ctx, tx, machine, affected, nil)
	if err != nil || len(targets) == 0 {
		return err
	}
	return publishConversationSessionChangesTx(ctx, tx, targets)
}

func collectRepositoryDependentScopeTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, repoPath string,
	affectedProjects map[string]bool,
	boundRoots map[string]bool,
) error {
	normRepoExpr := `replace(rtrim(snap.repository_path, '/\'), '\', '/')`
	normRootExpr := `replace(rtrim(snap.root_path, '/\'), '\', '/')`
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT s.project, snap.project
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE s.deleted_at IS NULL
		  AND snap.machine = ?
		  AND (`+normRepoExpr+` = ? OR `+normRootExpr+` = ?)`,
		machine, repoPath, repoPath,
	)
	if err != nil {
		return fmt.Errorf("finding projects referencing repository: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sp, snapP string
		if err := rows.Scan(&sp, &snapP); err != nil {
			return fmt.Errorf("scanning referencing project: %w", err)
		}
		if sp = strings.TrimSpace(sp); sp != "" {
			affectedProjects[sp] = true
		}
		if snapP = strings.TrimSpace(snapP); snapP != "" {
			affectedProjects[snapP] = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating referencing projects: %w", err)
	}

	rootRows, err := tx.QueryContext(ctx, `
		SELECT checkout_root
		FROM project_identity_checkout_states
		WHERE machine = ? AND repository_path = ?`,
		machine, repoPath,
	)
	if err != nil {
		return fmt.Errorf("finding checkouts bound to repository: %w", err)
	}
	defer rootRows.Close()
	for rootRows.Next() {
		var root string
		if err := rootRows.Scan(&root); err != nil {
			return fmt.Errorf("scanning bound checkout root: %w", err)
		}
		if root != "" {
			boundRoots[root] = true
		}
	}
	return rootRows.Err()
}

func listUnknownConversationSessionsForRepoScopeTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	affectedProjects map[string]bool,
	boundRoots map[string]bool,
) ([]conversationSessionChangeTarget, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.project, snap.project, s.cwd, snap.root_path, s.deleted_at IS NOT NULL
		FROM sessions s
		JOIN session_project_identity_snapshots snap ON snap.session_id = s.id
		WHERE s.machine = ?
		  AND snap.remote_resolution = 'unknown'
		  AND snap.git_remote = ''
		  AND snap.repository_path = ''
		  AND (EXISTS (SELECT 1 FROM conversation_messages cm WHERE cm.session_id = s.id AND cm.removed = 0)
		    OR EXISTS (SELECT 1 FROM conversation_session_changes cc WHERE cc.session_id = s.id))
		ORDER BY s.id`, machine,
	)
	if err != nil {
		return nil, fmt.Errorf("listing dependent unknown sessions for repository change: %w", err)
	}
	defer rows.Close()
	var targets []conversationSessionChangeTarget
	for rows.Next() {
		var id, sessProj, snapProj, cwd, rootPath string
		var deleted bool
		if err := rows.Scan(&id, &sessProj, &snapProj, &cwd, &rootPath, &deleted); err != nil {
			return nil, fmt.Errorf("scanning dependent unknown session: %w", err)
		}
		matched := affectedProjects[strings.TrimSpace(sessProj)] || affectedProjects[strings.TrimSpace(snapProj)]
		if !matched && len(boundRoots) > 0 {
			for bound := range boundRoots {
				if worktree.PathWithinRoot(cwd, bound) || worktree.PathWithinRoot(rootPath, bound) {
					matched = true
					break
				}
			}
		}
		if matched {
			targets = append(targets, conversationSessionChangeTarget{id: id, deleted: deleted})
		}
	}
	return targets, rows.Err()
}

// republishUnknownSessionsForCheckoutStateChangeTx publishes conversation
// session revisions for unknown sessions whose checkout root matches
// checkoutRoot when that checkout's presence or repository binding changes.
func republishUnknownSessionsForCheckoutStateChangeTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, checkoutRoot string,
	mappings []WorktreeProjectMapping,
) error {
	active, err := conversationExportActiveTx(contextTransaction{ctx: ctx, tx: tx})
	if err != nil || !active {
		return err
	}
	targets, err := listUnknownConversationSessionsForCheckoutRootTx(ctx, tx, machine, checkoutRoot, mappings)
	if err != nil || len(targets) == 0 {
		return err
	}
	return publishConversationSessionChangesTx(ctx, tx, targets)
}

func listUnknownConversationSessionsForCheckoutRootTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, checkoutRoot string,
	mappings []WorktreeProjectMapping,
) ([]conversationSessionChangeTarget, error) {
	normRoot := `replace(rtrim(snap.root_path, '/\'), '\', '/')`
	normCwd := `replace(rtrim(s.cwd, '/\'), '\', '/')`
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.cwd, snap.root_path, s.deleted_at IS NOT NULL
		FROM sessions s
		JOIN session_project_identity_snapshots snap ON snap.session_id = s.id
		WHERE s.machine = ?
		  AND snap.remote_resolution = 'unknown'
		  AND snap.git_remote = ''
		  AND snap.repository_path = ''
		  AND (
			`+normRoot+` = ? OR substr(`+normRoot+`, 1, length(?) + 1) = ? || '/'
			OR `+normCwd+` = ? OR substr(`+normCwd+`, 1, length(?) + 1) = ? || '/'
		  )
		  AND (EXISTS (SELECT 1 FROM conversation_messages cm WHERE cm.session_id = s.id AND cm.removed = 0)
		    OR EXISTS (SELECT 1 FROM conversation_session_changes cc WHERE cc.session_id = s.id))
		ORDER BY s.id`,
		machine,
		checkoutRoot, checkoutRoot, checkoutRoot,
		checkoutRoot, checkoutRoot, checkoutRoot,
	)
	if err != nil {
		return nil, fmt.Errorf("listing dependent unknown sessions for checkout change: %w", err)
	}
	defer rows.Close()
	matchesCheckout := func(raw string) bool {
		if strings.TrimSpace(raw) == "" {
			return false
		}
		known := worktree.MatchKnownLayout(raw)
		customBound, customExact := mappingCheckoutBoundary(mappings, raw)
		root := cmp.Or(exactCheckoutRootForPath(known, customBound, customExact), canonicalCatalogPath(raw))
		return root == checkoutRoot
	}
	var targets []conversationSessionChangeTarget
	for rows.Next() {
		var id, cwd, rootPath string
		var deleted bool
		if err := rows.Scan(&id, &cwd, &rootPath, &deleted); err != nil {
			return nil, fmt.Errorf("scanning dependent checkout session: %w", err)
		}
		if matchesCheckout(cwd) || matchesCheckout(rootPath) {
			targets = append(targets, conversationSessionChangeTarget{id: id, deleted: deleted})
		}
	}
	return targets, rows.Err()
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

func markProjectIdentityCatalogSeededTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET
			value = '1',
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		projectIdentityCatalogSeededKey,
	); err != nil {
		return fmt.Errorf("marking project identity catalog seeded: %w", err)
	}
	return nil
}

// ensureProjectIdentityCatalogSeededLocked populates the repository and
// checkout state catalogs once from existing session snapshots, tracked by a
// durable archive_metadata marker so deferred daemon startup runs it reliably.
func ensureProjectIdentityCatalogSeededLocked(ctx context.Context, w *writerHandle) error {
	var seeded bool
	if err := w.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key = ?)`,
		projectIdentityCatalogSeededKey,
	).Scan(&seeded); err != nil {
		return fmt.Errorf("checking project identity catalog seed marker: %w", err)
	}
	if seeded {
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
	if err := markProjectIdentityCatalogSeededTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// seedProjectIdentityCatalogTx reduces existing live Git session snapshots into
// project_identity_repositories and project_identity_checkout_states without
// overwriting newer entries or guessing presence for unverified unknown rows.
func seedProjectIdentityCatalogTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT snap.machine, snap.root_path, snap.repository_path,
			snap.git_remote, snap.git_remote_name, snap.normalized_remote,
			snap.remote_resolution, snap.remote_candidate_count,
			snap.worktree_relationship, snap.observed_at,
			COALESCE(s.cwd, '')
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE s.deleted_at IS NULL
		  AND snap.recorded_git_remote = ''
		  AND snap.machine != ''
		  AND snap.remote_resolution != 'unknown'`)
	if err != nil {
		return fmt.Errorf("scanning snapshots for project identity catalog seed: %w", err)
	}
	defer rows.Close()

	repos := make(map[presentCheckoutKey]ProjectRepository)
	states := make(map[presentCheckoutKey]CheckoutState)

	for rows.Next() {
		var machine, rootPath, repoPath, gitRemote, gitRemoteName, normalizedRemote string
		var resolution export.ProjectResolution
		var candidates int
		var relationship export.WorktreeRelationship
		var obsStr, cwd string
		if err := rows.Scan(
			&machine, &rootPath, &repoPath, &gitRemote, &gitRemoteName, &normalizedRemote,
			&resolution, &candidates, &relationship, &obsStr, &cwd,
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
			ObservedAt:           obsAt,
		}
		if !isLiveGitObservation(obs) {
			continue
		}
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
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating snapshots for project identity catalog seed: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing snapshots for project identity catalog seed: %w", err)
	}

	for _, repo := range repos {
		if _, err := upsertProjectRepositoryTx(ctx, tx, repo); err != nil {
			return err
		}
	}
	for _, state := range states {
		if _, err := upsertCheckoutStateTx(ctx, tx, state); err != nil {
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
			if _, err := upsertProjectRepositoryTx(ctx, tx, repo); err != nil {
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
			if _, err := upsertCheckoutStateTx(ctx, tx, state); err != nil {
				return err
			}
		}
	}

	if !hadCatalog {
		if err := seedProjectIdentityCatalogTx(ctx, tx); err != nil {
			return err
		}
	}
	return markProjectIdentityCatalogSeededTx(ctx, tx)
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
	invSelect := "''"
	if oldDBHasColumn(ctx, tx, "project_identity_checkout_states", "invalidated_at") {
		invSelect = "invalidated_at"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT machine, checkout_root, state, repository_path, `+invSelect+`, observed_at
		FROM old_db.project_identity_checkout_states`)
	if err != nil {
		return nil, fmt.Errorf("reading old project identity checkout states: %w", err)
	}
	defer rows.Close()
	var oldStates []CheckoutState
	for rows.Next() {
		var state CheckoutState
		var stateStr, invStr, obsStr string
		if err := rows.Scan(
			&state.Machine, &state.CheckoutRoot, &stateStr, &state.RepositoryPath, &invStr, &obsStr,
		); err != nil {
			return nil, fmt.Errorf("scanning old project identity checkout state: %w", err)
		}
		state.State = CheckoutStateKind(stateStr)
		if invStr != "" {
			if t, parseErr := time.Parse(time.RFC3339Nano, invStr); parseErr == nil {
				state.InvalidatedAt = t
			}
		}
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
