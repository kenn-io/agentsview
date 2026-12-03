package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
)

// RemoteOriginSessionIdentity carries originating-machine project, working
// directory, Git remote, and worktree identity for one raw session.
type RemoteOriginSessionIdentity struct {
	SessionID            string                      `json:"session_id"`
	Project              string                      `json:"project"`
	Cwd                  string                      `json:"cwd,omitempty"`
	RootPath             string                      `json:"root_path,omitempty"`
	GitRemote            string                      `json:"git_remote,omitempty"`
	GitRemoteName        string                      `json:"git_remote_name,omitempty"`
	RepositoryPath       string                      `json:"repository_path,omitempty"`
	WorktreeName         string                      `json:"worktree_name,omitempty"`
	WorktreeRootPath     string                      `json:"worktree_root_path,omitempty"`
	WorktreeRelationship export.WorktreeRelationship `json:"worktree_relationship,omitempty"`
	CheckoutState        export.CheckoutState        `json:"checkout_state,omitempty"`
	GitBranch            string                      `json:"git_branch,omitempty"`
	RemoteResolution     export.ProjectResolution    `json:"remote_resolution,omitempty"`
	RemoteCandidateCount int                         `json:"remote_candidate_count,omitempty"`
	ObservedAt           string                      `json:"observed_at,omitempty"`
}

// RemoteOriginPathIdentity carries originating-machine repository and worktree
// identity resolved for one remote filesystem path.
type RemoteOriginPathIdentity struct {
	Path                 string                      `json:"path"`
	Project              string                      `json:"project,omitempty"`
	RootPath             string                      `json:"root_path,omitempty"`
	GitRemote            string                      `json:"git_remote,omitempty"`
	GitRemoteName        string                      `json:"git_remote_name,omitempty"`
	RepositoryPath       string                      `json:"repository_path,omitempty"`
	WorktreeName         string                      `json:"worktree_name,omitempty"`
	WorktreeRootPath     string                      `json:"worktree_root_path,omitempty"`
	WorktreeRelationship export.WorktreeRelationship `json:"worktree_relationship,omitempty"`
	CheckoutState        export.CheckoutState        `json:"checkout_state,omitempty"`
	GitBranch            string                      `json:"git_branch,omitempty"`
	RemoteResolution     export.ProjectResolution    `json:"remote_resolution,omitempty"`
	RemoteCandidateCount int                         `json:"remote_candidate_count,omitempty"`
	IsGitRepo            bool                        `json:"is_git_repo,omitempty"`
}

// RemoteOriginRepositoryTouch carries originating-machine tool-call repository
// touch evidence for one raw session call.
type RemoteOriginRepositoryTouch struct {
	SessionID         string                    `json:"session_id"`
	MessageOrdinal    int                       `json:"message_ordinal"`
	CallIndex         int                       `json:"call_index"`
	ToolUseID         string                    `json:"tool_use_id,omitempty"`
	RepositoryTouches []export.ProjectReference `json:"repository_touches"`
}

// LocalOriginMetadataCursor records the serving archive watermarks already
// observed by a collector.
type LocalOriginMetadataCursor struct {
	DatabaseID               string
	AfterSnapshotRevision    int64
	AfterObservationRevision int64
	AfterTouchID             int64
	AfterTouchChangeRevision int64
}

// LocalOriginMetadataSnapshot holds originating-machine identity and touch
// records read from the local SQLite archive.
type LocalOriginMetadataSnapshot struct {
	Full                bool
	DatabaseID          string
	SnapshotRevision    int64
	ObservationRevision int64
	TouchID             int64
	TouchChangeRevision int64
	Sessions            []RemoteOriginSessionIdentity
	SessionDeletes      []string
	PathIdentities      []RemoteOriginPathIdentity
	RepositoryTouches   []RemoteOriginRepositoryTouch
}

// RemoteOriginMetadataApply carries decoded origin identity updates to apply
// to already-imported sessions on a collector.
type RemoteOriginMetadataApply struct {
	Sessions          []RemoteOriginSessionIdentity
	PathIdentities    map[string]RemoteOriginPathIdentity
	RepositoryTouches []RemoteOriginRepositoryTouch
}

// LoadLocalOriginMetadata reads originating-machine session identity snapshots,
// path observations, and tool-call repository touches for this archive's own
// local sessions. It never publishes sessions imported from third-party remote
// hosts and performs read-only queries only.
func (db *DB) LoadLocalOriginMetadata(
	ctx context.Context,
	extraLocalMachines []string,
	cursor LocalOriginMetadataCursor,
) (LocalOriginMetadataSnapshot, error) {
	reader := db.getReader()
	var snap LocalOriginMetadataSnapshot

	dbID, _, err := databaseIDAndUsagePricingRevisionFrom(ctx, reader)
	if err != nil {
		return snap, err
	}
	snap.DatabaseID = dbID

	localMachines, err := loadLocalOriginMachineKeys(ctx, reader, extraLocalMachines)
	if err != nil {
		return snap, err
	}
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) FROM session_project_identity_snapshot_changes`,
	).Scan(&snap.SnapshotRevision); err != nil {
		return snap, fmt.Errorf("reading snapshot change watermark: %w", err)
	}
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) FROM project_identity_observation_changes`,
	).Scan(&snap.ObservationRevision); err != nil {
		return snap, fmt.Errorf("reading observation change watermark: %w", err)
	}
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM tool_calls WHERE repository_touches IS NOT NULL`,
	).Scan(&snap.TouchID); err != nil {
		return snap, fmt.Errorf("reading repository touch watermark: %w", err)
	}
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) FROM conversation_tool_changes`,
	).Scan(&snap.TouchChangeRevision); err != nil {
		// Older archives may not yet have conversation_tool_changes; keep 0.
		snap.TouchChangeRevision = 0
	}

	snap.Full = cursor.DatabaseID == "" || cursor.DatabaseID != dbID ||
		cursor.AfterSnapshotRevision < 0 || cursor.AfterObservationRevision < 0 ||
		cursor.AfterTouchID < 0 || cursor.AfterTouchChangeRevision < 0

	if snap.Full {
		sessions, err := loadAllLocalOriginSessions(ctx, reader, localMachines)
		if err != nil {
			return snap, err
		}
		snap.Sessions = sessions
		paths, err := loadAllLocalOriginPaths(ctx, reader, localMachines)
		if err != nil {
			return snap, err
		}
		snap.PathIdentities = paths
		touches, err := loadAllLocalOriginTouches(ctx, reader, localMachines)
		if err != nil {
			return snap, err
		}
		snap.RepositoryTouches = touches
		return snap, nil
	}

	var changedSessionIDs []string
	if snap.SnapshotRevision > cursor.AfterSnapshotRevision {
		sessions, deletes, err := loadDeltaLocalOriginSessions(
			ctx, reader, localMachines, cursor.AfterSnapshotRevision, snap.SnapshotRevision,
		)
		if err != nil {
			return snap, err
		}
		snap.Sessions = sessions
		snap.SessionDeletes = deletes
		for _, item := range sessions {
			changedSessionIDs = append(changedSessionIDs, item.SessionID)
		}
	}
	if snap.ObservationRevision > cursor.AfterObservationRevision {
		paths, err := loadDeltaLocalOriginPaths(
			ctx, reader, localMachines, cursor.AfterObservationRevision, snap.ObservationRevision,
		)
		if err != nil {
			return snap, err
		}
		snap.PathIdentities = paths
	}
	if snap.TouchID > cursor.AfterTouchID ||
		snap.TouchChangeRevision > cursor.AfterTouchChangeRevision ||
		len(changedSessionIDs) > 0 {
		touches, err := loadDeltaLocalOriginTouches(
			ctx, reader, localMachines, cursor.AfterTouchID, cursor.AfterTouchChangeRevision, changedSessionIDs,
		)
		if err != nil {
			return snap, err
		}
		snap.RepositoryTouches = touches
	}
	return snap, nil
}

func loadLocalOriginMachineKeys(
	ctx context.Context,
	reader *readerHandle,
	extra []string,
) ([]string, error) {
	set := map[string]struct{}{
		"":      {},
		"local": {},
	}
	for _, machine := range extra {
		if trimmed := strings.TrimSpace(machine); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	var localID string
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE((SELECT value FROM pg_sync_state WHERE key = 'artifact_local_installation_id'), '')`,
	).Scan(&localID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("reading local installation id: %w", err)
	}
	localID = strings.TrimSpace(localID)
	if localID != "" {
		set[localID] = struct{}{}
		rows, err := reader.QueryContext(ctx, `
			SELECT substr(key, length('machine_alias:') + 1)
			FROM pg_sync_state
			WHERE key LIKE 'machine\_alias:%' ESCAPE '\' AND value = ?`, localID)
		if err != nil {
			return nil, fmt.Errorf("reading local machine aliases: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var alias string
			if err := rows.Scan(&alias); err != nil {
				return nil, fmt.Errorf("scanning local machine alias: %w", err)
			}
			if trimmed := strings.TrimSpace(alias); trimmed != "" {
				set[trimmed] = struct{}{}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterating local machine aliases: %w", err)
		}
	}
	machines := make([]string, 0, len(set))
	for machine := range set {
		machines = append(machines, machine)
	}
	slices.Sort(machines)
	return machines, nil
}

func sqlInPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func localMachineArgs(machines []string) []any {
	args := make([]any, len(machines))
	for i, machine := range machines {
		args[i] = machine
	}
	return args
}

func loadAllLocalOriginSessions(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
) ([]RemoteOriginSessionIdentity, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	query := `
		SELECT
			s.id,
			COALESCE(NULLIF(s.project, ''), COALESCE(snap.project, '')),
			COALESCE(s.cwd, ''),
			COALESCE(snap.root_path, ''),
			COALESCE(snap.git_remote, ''),
			COALESCE(snap.git_remote_name, ''),
			COALESCE(snap.repository_path, ''),
			COALESCE(snap.worktree_name, ''),
			COALESCE(snap.worktree_root_path, ''),
			COALESCE(snap.worktree_relationship, 'unknown'),
			COALESCE(snap.checkout_state, 'unknown'),
			COALESCE(snap.git_branch, ''),
			COALESCE(snap.remote_resolution, 'unknown'),
			COALESCE(snap.remote_candidate_count, 0),
			COALESCE(snap.observed_at, '')
		FROM sessions s
		LEFT JOIN session_project_identity_snapshots snap
		  ON snap.session_id = s.id
		WHERE s.deleted_at IS NULL
		  AND COALESCE(s.machine, '') IN (` + inClause + `)
		  AND (COALESCE(s.project, '') != '' OR COALESCE(s.cwd, '') != '' OR snap.session_id IS NOT NULL)
		ORDER BY s.id`
	rows, err := reader.QueryContext(ctx, query, localMachineArgs(localMachines)...)
	if err != nil {
		return nil, fmt.Errorf("listing local origin session identities: %w", err)
	}
	defer rows.Close()
	return scanOriginSessionIdentities(rows)
}

func loadDeltaLocalOriginSessions(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
	afterRevision, throughRevision int64,
) ([]RemoteOriginSessionIdentity, []string, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	args := make([]any, 0, 2+len(localMachines))
	args = append(args, afterRevision, throughRevision)
	args = append(args, localMachineArgs(localMachines)...)
	query := `
		SELECT
			s.id,
			COALESCE(NULLIF(s.project, ''), COALESCE(snap.project, '')),
			COALESCE(s.cwd, ''),
			COALESCE(snap.root_path, ''),
			COALESCE(snap.git_remote, ''),
			COALESCE(snap.git_remote_name, ''),
			COALESCE(snap.repository_path, ''),
			COALESCE(snap.worktree_name, ''),
			COALESCE(snap.worktree_root_path, ''),
			COALESCE(snap.worktree_relationship, 'unknown'),
			COALESCE(snap.checkout_state, 'unknown'),
			COALESCE(snap.git_branch, ''),
			COALESCE(snap.remote_resolution, 'unknown'),
			COALESCE(snap.remote_candidate_count, 0),
			COALESCE(snap.observed_at, '')
		FROM session_project_identity_snapshot_changes c
		JOIN sessions s ON s.id = c.session_id
		JOIN session_project_identity_snapshots snap ON snap.session_id = s.id
		WHERE c.revision > ? AND c.revision <= ? AND c.deleted = 0
		  AND s.deleted_at IS NULL
		  AND COALESCE(s.machine, '') IN (` + inClause + `)
		GROUP BY s.id
		ORDER BY s.id`
	sessions, err := func() ([]RemoteOriginSessionIdentity, error) {
		rows, err := reader.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("listing changed local origin session identities: %w", err)
		}
		defer rows.Close()
		return scanOriginSessionIdentities(rows)
	}()
	if err != nil {
		return nil, nil, err
	}

	delRows, err := reader.QueryContext(ctx, `
		SELECT DISTINCT c.session_id
		FROM session_project_identity_snapshot_changes c
		WHERE c.revision > ? AND c.revision <= ? AND c.deleted = 1
		  AND NOT EXISTS (
			SELECT 1 FROM session_project_identity_snapshots snap
			WHERE snap.session_id = c.session_id
		  )
		ORDER BY c.session_id`, afterRevision, throughRevision)
	if err != nil {
		return nil, nil, fmt.Errorf("listing deleted local origin session identities: %w", err)
	}
	defer delRows.Close()
	var deletes []string
	for delRows.Next() {
		var id string
		if err := delRows.Scan(&id); err != nil {
			return nil, nil, fmt.Errorf("scanning deleted local origin session id: %w", err)
		}
		deletes = append(deletes, id)
	}
	if err := delRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterating deleted local origin session ids: %w", err)
	}
	return sessions, deletes, nil
}

func scanOriginSessionIdentities(rows *sql.Rows) ([]RemoteOriginSessionIdentity, error) {
	var out []RemoteOriginSessionIdentity
	for rows.Next() {
		var item RemoteOriginSessionIdentity
		var worktreeRel, checkoutState, remoteRes string
		if err := rows.Scan(
			&item.SessionID,
			&item.Project,
			&item.Cwd,
			&item.RootPath,
			&item.GitRemote,
			&item.GitRemoteName,
			&item.RepositoryPath,
			&item.WorktreeName,
			&item.WorktreeRootPath,
			&worktreeRel,
			&checkoutState,
			&item.GitBranch,
			&remoteRes,
			&item.RemoteCandidateCount,
			&item.ObservedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning local origin session identity: %w", err)
		}
		item.WorktreeRelationship = export.WorktreeRelationship(worktreeRel)
		item.CheckoutState = export.CheckoutState(checkoutState)
		item.RemoteResolution = export.ProjectResolution(remoteRes)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating local origin session identities: %w", err)
	}
	return out, nil
}

func loadAllLocalOriginPaths(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
) ([]RemoteOriginPathIdentity, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	query := `
		SELECT
			root_path, project, git_remote, git_remote_name, repository_path,
			worktree_name, worktree_root_path, worktree_relationship,
			checkout_state, git_branch, remote_resolution, remote_candidate_count
		FROM project_identity_observations
		WHERE COALESCE(machine, '') IN (` + inClause + `)
		  AND TRIM(root_path) != ''
		ORDER BY root_path, CASE WHEN git_remote != '' THEN 0 ELSE 1 END, observed_at DESC`
	rows, err := reader.QueryContext(ctx, query, localMachineArgs(localMachines)...)
	if err != nil {
		return nil, fmt.Errorf("listing local origin path identities: %w", err)
	}
	defer rows.Close()
	return scanOriginPathIdentities(rows)
}

func loadDeltaLocalOriginPaths(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
	afterRevision, throughRevision int64,
) ([]RemoteOriginPathIdentity, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	args := make([]any, 0, 2+len(localMachines))
	args = append(args, afterRevision, throughRevision)
	args = append(args, localMachineArgs(localMachines)...)
	query := `
		SELECT
			o.root_path, o.project, o.git_remote, o.git_remote_name, o.repository_path,
			o.worktree_name, o.worktree_root_path, o.worktree_relationship,
			o.checkout_state, o.git_branch, o.remote_resolution, o.remote_candidate_count
		FROM project_identity_observation_changes c
		JOIN project_identity_observations o
		  ON o.project = c.project AND o.machine = c.machine
		 AND o.root_path = c.root_path AND o.git_remote = c.git_remote
		WHERE c.revision > ? AND c.revision <= ? AND c.deleted = 0
		  AND COALESCE(o.machine, '') IN (` + inClause + `)
		  AND TRIM(o.root_path) != ''
		ORDER BY o.root_path, CASE WHEN o.git_remote != '' THEN 0 ELSE 1 END, o.observed_at DESC`
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing changed local origin path identities: %w", err)
	}
	defer rows.Close()
	return scanOriginPathIdentities(rows)
}

func scanOriginPathIdentities(rows *sql.Rows) ([]RemoteOriginPathIdentity, error) {
	seen := make(map[string]struct{})
	var out []RemoteOriginPathIdentity
	for rows.Next() {
		var item RemoteOriginPathIdentity
		var worktreeRel, checkoutState, remoteRes string
		if err := rows.Scan(
			&item.RootPath,
			&item.Project,
			&item.GitRemote,
			&item.GitRemoteName,
			&item.RepositoryPath,
			&item.WorktreeName,
			&item.WorktreeRootPath,
			&worktreeRel,
			&checkoutState,
			&item.GitBranch,
			&remoteRes,
			&item.RemoteCandidateCount,
		); err != nil {
			return nil, fmt.Errorf("scanning local origin path identity: %w", err)
		}
		item.Path = item.RootPath
		if _, exists := seen[item.Path]; exists {
			continue
		}
		seen[item.Path] = struct{}{}
		item.WorktreeRelationship = export.WorktreeRelationship(worktreeRel)
		item.CheckoutState = export.CheckoutState(checkoutState)
		item.RemoteResolution = export.ProjectResolution(remoteRes)
		item.IsGitRepo = item.RepositoryPath != "" || item.GitRemote != "" ||
			item.WorktreeRelationship == export.WorktreeMain ||
			item.WorktreeRelationship == export.WorktreeLinked
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating local origin path identities: %w", err)
	}
	return out, nil
}

func loadAllLocalOriginTouches(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
) ([]RemoteOriginRepositoryTouch, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	query := `
		SELECT t.session_id, m.ordinal, COALESCE(t.call_index, 0),
		       COALESCE(t.tool_use_id, ''), t.repository_touches
		FROM tool_calls t
		JOIN messages m ON m.id = t.message_id
		JOIN sessions s ON s.id = t.session_id
		WHERE s.deleted_at IS NULL
		  AND COALESCE(s.machine, '') IN (` + inClause + `)
		  AND t.repository_touches IS NOT NULL AND t.repository_touches != ''
		ORDER BY t.session_id, m.ordinal, COALESCE(t.call_index, 0), t.id`
	rows, err := reader.QueryContext(ctx, query, localMachineArgs(localMachines)...)
	if err != nil {
		return nil, fmt.Errorf("listing local origin repository touches: %w", err)
	}
	defer rows.Close()
	return scanOriginTouches(rows)
}

func loadDeltaLocalOriginTouches(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
	afterTouchID, afterTouchChangeRev int64,
	changedSessionIDs []string,
) ([]RemoteOriginRepositoryTouch, error) {
	sessionSet := make(map[string]struct{}, len(changedSessionIDs))
	for _, id := range changedSessionIDs {
		sessionSet[id] = struct{}{}
	}
	inClause := sqlInPlaceholders(len(localMachines))

	if afterTouchID >= 0 {
		args := make([]any, 0, 1+len(localMachines))
		args = append(args, afterTouchID)
		args = append(args, localMachineArgs(localMachines)...)
		if err := func() error {
			rows, err := reader.QueryContext(ctx, `
				SELECT DISTINCT t.session_id
				FROM tool_calls t
				JOIN sessions s ON s.id = t.session_id
				WHERE t.id > ?
				  AND t.repository_touches IS NOT NULL AND t.repository_touches != ''
				  AND s.deleted_at IS NULL
				  AND COALESCE(s.machine, '') IN (`+inClause+`)`, args...)
			if err != nil {
				return fmt.Errorf("listing sessions with new repository touches: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning touched session id: %w", err)
				}
				sessionSet[id] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating touched session ids: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	if afterTouchChangeRev >= 0 {
		args := make([]any, 0, 1+len(localMachines))
		args = append(args, afterTouchChangeRev)
		args = append(args, localMachineArgs(localMachines)...)
		if err := func() error {
			rows, err := reader.QueryContext(ctx, `
				SELECT DISTINCT c.session_id
				FROM conversation_tool_changes c
				JOIN sessions s ON s.id = c.session_id
				WHERE c.revision > ?
				  AND s.deleted_at IS NULL
				  AND COALESCE(s.machine, '') IN (`+inClause+`)`, args...)
			if err != nil {
				return nil
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning changed touch session id: %w", err)
				}
				sessionSet[id] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating changed touch session ids: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}

	if len(sessionSet) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(sessionSet))
	for id := range sessionSet {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	var out []RemoteOriginRepositoryTouch
	err := queryChunked(ids, func(chunk []string) error {
		placeholders := sqlInPlaceholders(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := reader.QueryContext(ctx, `
			SELECT t.session_id, m.ordinal, COALESCE(t.call_index, 0),
			       COALESCE(t.tool_use_id, ''), t.repository_touches
			FROM tool_calls t
			JOIN messages m ON m.id = t.message_id
			WHERE t.session_id IN (`+placeholders+`)
			  AND t.repository_touches IS NOT NULL AND t.repository_touches != ''
			ORDER BY t.session_id, m.ordinal, COALESCE(t.call_index, 0), t.id`, args...)
		if err != nil {
			return fmt.Errorf("loading changed local origin repository touches: %w", err)
		}
		defer rows.Close()
		part, err := scanOriginTouches(rows)
		if err != nil {
			return err
		}
		out = append(out, part...)
		return nil
	})
	return out, err
}

func scanOriginTouches(rows *sql.Rows) ([]RemoteOriginRepositoryTouch, error) {
	var out []RemoteOriginRepositoryTouch
	for rows.Next() {
		var item RemoteOriginRepositoryTouch
		var raw string
		if err := rows.Scan(
			&item.SessionID,
			&item.MessageOrdinal,
			&item.CallIndex,
			&item.ToolUseID,
			&raw,
		); err != nil {
			return nil, fmt.Errorf("scanning local origin repository touch: %w", err)
		}
		refs, err := decodeArtifactRepositoryTouches(raw)
		if err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			continue
		}
		item.RepositoryTouches = refs
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating local origin repository touches: %w", err)
	}
	return out, nil
}

// SanitizeRemoteRepositoryTouches normalizes imported repository touches by
// dropping archive-local root keys on git_remote entries and clearing
// archive-local ancestor root keys.
func SanitizeRemoteRepositoryTouches(refs []export.ProjectReference) []export.ProjectReference {
	if len(refs) == 0 {
		return nil
	}
	out := make([]export.ProjectReference, len(refs))
	for i, ref := range refs {
		ref.Identity = export.ProjectCatalogIdentity(ref.Identity)
		ref.LocalAncestorRootKeys = nil
		out[i] = ref
	}
	return out
}

// ListRemoteHostCwds returns distinct non-empty working directories stored for
// sessions attributed to host.
func (db *DB) ListRemoteHostCwds(ctx context.Context, host string) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT DISTINCT cwd
		FROM sessions
		WHERE machine = ? AND deleted_at IS NULL AND TRIM(COALESCE(cwd, '')) != ''
		ORDER BY cwd`, host)
	if err != nil {
		return nil, fmt.Errorf("listing remote host cwds for %s: %w", host, err)
	}
	defer rows.Close()
	var cwds []string
	for rows.Next() {
		var cwd string
		if err := rows.Scan(&cwd); err != nil {
			return nil, fmt.Errorf("scanning remote host cwd: %w", err)
		}
		cwds = append(cwds, cwd)
	}
	return cwds, rows.Err()
}

// ApplyRemoteOriginMetadata updates already-imported sessions for host with
// originating-machine project identity, worktree attribution, working
// directories, and tool-call repository touches without reparsing raw files.
// Explicit collector-side session project assignments and worktree mappings
// keep precedence over origin project labels.
func (db *DB) ApplyRemoteOriginMetadata(
	ctx context.Context,
	host string,
	apply RemoteOriginMetadataApply,
) (int, error) {
	if len(apply.Sessions) == 0 && len(apply.PathIdentities) == 0 && len(apply.RepositoryTouches) == 0 {
		return 0, nil
	}
	prefix := host + "~"
	collectorMappings, err := db.ListActiveWorktreeProjectMappings(ctx, host)
	if err != nil {
		return 0, fmt.Errorf("loading collector worktree mappings for %s: %w", host, err)
	}

	updated := 0
	err = db.Update(ctx, func(tx *sql.Tx) error {
		assigned, err := loadAssignedProjectsInTx(ctx, tx, host)
		if err != nil {
			return err
		}

		// 1. Apply per-session authoritative snapshots.
		handled := make(map[string]struct{}, len(apply.Sessions))
		for _, item := range apply.Sessions {
			storedID := prefix + item.SessionID
			handled[storedID] = struct{}{}
			changed, err := applyOriginSessionTx(ctx, tx, host, storedID, item, assigned, collectorMappings)
			if err != nil {
				return err
			}
			if changed {
				updated++
			}
		}

		// 2. Apply path-level identities to existing sessions for host not
		// already covered by a per-session snapshot (e.g. DB-less remote host).
		if len(apply.PathIdentities) > 0 {
			type candidate struct {
				id, project, cwd string
			}
			candidates, err := func() ([]candidate, error) {
				rows, err := tx.QueryContext(ctx, `
					SELECT id, project, COALESCE(cwd, '')
					FROM sessions
					WHERE machine = ? AND deleted_at IS NULL AND TRIM(COALESCE(cwd, '')) != ''`, host)
				if err != nil {
					return nil, fmt.Errorf("listing host sessions for path origin metadata: %w", err)
				}
				defer rows.Close()
				var out []candidate
				for rows.Next() {
					var c candidate
					if err := rows.Scan(&c.id, &c.project, &c.cwd); err != nil {
						return nil, fmt.Errorf("scanning host session for path origin metadata: %w", err)
					}
					if _, ok := handled[c.id]; !ok {
						out = append(out, c)
					}
				}
				return out, rows.Err()
			}()
			if err != nil {
				return err
			}
			for _, c := range candidates {
				pathID, ok := matchOriginPathIdentity(apply.PathIdentities, c.cwd)
				if !ok {
					continue
				}
				synth := RemoteOriginSessionIdentity{
					SessionID:            strings.TrimPrefix(c.id, prefix),
					Project:              pathID.Project,
					Cwd:                  c.cwd,
					RootPath:             pathID.RootPath,
					GitRemote:            pathID.GitRemote,
					GitRemoteName:        pathID.GitRemoteName,
					RepositoryPath:       pathID.RepositoryPath,
					WorktreeName:         pathID.WorktreeName,
					WorktreeRootPath:     pathID.WorktreeRootPath,
					WorktreeRelationship: pathID.WorktreeRelationship,
					CheckoutState:        pathID.CheckoutState,
					GitBranch:            pathID.GitBranch,
					RemoteResolution:     pathID.RemoteResolution,
					RemoteCandidateCount: pathID.RemoteCandidateCount,
				}
				changed, err := applyOriginSessionTx(ctx, tx, host, c.id, synth, assigned, collectorMappings)
				if err != nil {
					return err
				}
				if changed {
					updated++
				}
			}
		}

		// 3. Apply tool-call repository touches to existing sessions.
		if len(apply.RepositoryTouches) > 0 {
			touchUpdated, err := applyOriginTouchesTx(ctx, tx, prefix, apply.RepositoryTouches)
			if err != nil {
				return err
			}
			updated += touchUpdated
		}
		return nil
	})
	return updated, err
}

func loadAssignedProjectsInTx(
	ctx context.Context,
	tx *sql.Tx,
	host string,
) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT spa.session_id, spa.project
		FROM session_project_assignments spa
		JOIN sessions s ON s.id = spa.session_id
		WHERE s.machine = ?`, host)
	if err != nil {
		return nil, fmt.Errorf("loading assigned projects for %s: %w", host, err)
	}
	defer rows.Close()
	assigned := make(map[string]string)
	for rows.Next() {
		var id, proj string
		if err := rows.Scan(&id, &proj); err != nil {
			return nil, fmt.Errorf("scanning assigned project: %w", err)
		}
		assigned[id] = proj
	}
	return assigned, rows.Err()
}

func applyOriginSessionTx(
	ctx context.Context,
	tx *sql.Tx,
	host string,
	storedID string,
	item RemoteOriginSessionIdentity,
	assigned map[string]string,
	collectorMappings []WorktreeProjectMapping,
) (bool, error) {
	var curProject, curCwd string
	err := tx.QueryRowContext(ctx, `
		SELECT project, COALESCE(cwd, '')
		FROM sessions
		WHERE id = ? AND machine = ? AND deleted_at IS NULL`,
		storedID, host,
	).Scan(&curProject, &curCwd)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading remote session %s: %w", storedID, err)
	}

	nextCwd := curCwd
	if nextCwd == "" && strings.TrimSpace(item.Cwd) != "" {
		nextCwd = strings.TrimSpace(item.Cwd)
	}
	nextProject := curProject
	if manual, hasManual := assigned[storedID]; hasManual {
		nextProject = manual
	} else {
		baseProject := strings.TrimSpace(item.Project)
		if baseProject == "" {
			baseProject = curProject
		}
		if nextCwd != "" && len(collectorMappings) > 0 {
			if mapped, ok := ResolveWorktreeProjectFromSortedMappings(collectorMappings, nextCwd, baseProject); ok {
				baseProject = mapped
			}
		}
		if baseProject != "" {
			nextProject = baseProject
		}
	}

	changed := false
	if nextProject != curProject || nextCwd != curCwd {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET project = ?, cwd = ? WHERE id = ?`,
			nextProject, nextCwd, storedID,
		); err != nil {
			return false, fmt.Errorf("updating remote session %s metadata: %w", storedID, err)
		}
		changed = true
	}

	if nextProject == "" {
		return changed, nil
	}

	observedAt := time.Now().UTC()
	if item.ObservedAt != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, item.ObservedAt); parseErr == nil {
			observedAt = parsed.UTC()
		}
	}
	rootPath := strings.TrimSpace(item.RootPath)
	if rootPath == "" {
		rootPath = nextCwd
	}
	obs := export.ProjectIdentityObservation{
		SessionID:            storedID,
		Project:              nextProject,
		Machine:              host,
		RootPath:             rootPath,
		GitRemote:            strings.TrimSpace(item.GitRemote),
		GitRemoteName:        strings.TrimSpace(item.GitRemoteName),
		RepositoryPath:       strings.TrimSpace(item.RepositoryPath),
		WorktreeName:         strings.TrimSpace(item.WorktreeName),
		WorktreeRootPath:     strings.TrimSpace(item.WorktreeRootPath),
		WorktreeRelationship: item.WorktreeRelationship,
		CheckoutState:        item.CheckoutState,
		GitBranch:            strings.TrimSpace(item.GitBranch),
		RemoteResolution:     item.RemoteResolution,
		RemoteCandidateCount: item.RemoteCandidateCount,
		ObservedAt:           observedAt,
	}

	// Preserve parser-recorded git remote if the collector already captured one
	// (for example Codex git.repository_url) and the origin snapshot lacks one.
	var existingRecordedRemote, existingProject, existingRoot, existingRemote string
	var existingRepoPath, existingWorktreeRel, existingResolution string
	snapErr := tx.QueryRowContext(ctx, `
		SELECT project, root_path, git_remote, COALESCE(recorded_git_remote, ''),
		       repository_path, worktree_relationship, remote_resolution
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, storedID,
	).Scan(&existingProject, &existingRoot, &existingRemote, &existingRecordedRemote,
		&existingRepoPath, &existingWorktreeRel, &existingResolution)
	hasExisting := snapErr == nil
	if snapErr != nil && !errors.Is(snapErr, sql.ErrNoRows) {
		return changed, fmt.Errorf("reading existing snapshot for %s: %w", storedID, snapErr)
	}
	if obs.GitRemote == "" && strings.TrimSpace(existingRecordedRemote) != "" {
		obs = export.WithRecordedGitRemote(obs, existingRecordedRemote)
	}
	normalized, err := normalizeProjectIdentityObservation(obs)
	if err != nil {
		return changed, err
	}

	// Skip no-op snapshot rewrites when every meaningful field already matches.
	if hasExisting &&
		existingProject == normalized.Project &&
		existingRoot == normalized.RootPath &&
		existingRemote == normalized.GitRemote &&
		existingRepoPath == normalized.RepositoryPath &&
		existingWorktreeRel == string(normalized.WorktreeRelationship) &&
		existingResolution == string(normalized.RemoteResolution) {
		return changed, nil
	}

	recordedRemote := existingRecordedRemote
	if normalized.SourceRecorded && normalized.GitRemote != "" {
		recordedRemote = normalized.GitRemote
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_project_identity_snapshots (
			session_id, project, machine, root_path, git_remote,
			git_remote_name, recorded_git_remote, repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			project = excluded.project,
			machine = excluded.machine,
			root_path = excluded.root_path,
			git_remote = excluded.git_remote,
			git_remote_name = excluded.git_remote_name,
			recorded_git_remote = COALESCE(NULLIF(excluded.recorded_git_remote, ''),
				session_project_identity_snapshots.recorded_git_remote),
			repository_path = excluded.repository_path,
			worktree_name = excluded.worktree_name,
			worktree_root_path = excluded.worktree_root_path,
			worktree_relationship = excluded.worktree_relationship,
			checkout_state = excluded.checkout_state,
			git_branch = excluded.git_branch,
			remote_resolution = excluded.remote_resolution,
			remote_candidate_count = excluded.remote_candidate_count,
			observed_at = excluded.observed_at,
			normalized_remote = excluded.normalized_remote,
			key_source = excluded.key_source,
			key = excluded.key`,
		normalized.SessionID, normalized.Project, normalized.Machine, normalized.RootPath,
		normalized.GitRemote, normalized.GitRemoteName, recordedRemote, normalized.RepositoryPath,
		normalized.WorktreeName, normalized.WorktreeRootPath, normalized.WorktreeRelationship,
		normalized.CheckoutState, normalized.GitBranch, normalized.RemoteResolution,
		normalized.RemoteCandidateCount, normalized.ObservedAt.UTC().Format(time.RFC3339Nano),
		normalized.NormalizedRemote, normalized.KeySource, normalized.Key,
	); err != nil {
		return changed, fmt.Errorf("upserting origin identity snapshot for %s: %w", storedID, err)
	}

	if err := upsertProjectIdentityObservationExec(
		ctx, tx, func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		}, normalized,
	); err != nil {
		return changed, fmt.Errorf("upserting origin project identity observation for %s: %w", storedID, err)
	}

	if hasExisting && (existingProject != normalized.Project || existingRoot != normalized.RootPath || existingRemote != normalized.GitRemote) {
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, host, existingRoot, existingRemote,
			[]string{existingProject, curProject, normalized.Project},
		); err != nil {
			return changed, fmt.Errorf("reconciling previous origin identity aggregate for %s: %w", storedID, err)
		}
	}
	return true, nil
}

func applyOriginTouchesTx(
	ctx context.Context,
	tx *sql.Tx,
	prefix string,
	touches []RemoteOriginRepositoryTouch,
) (int, error) {
	ctxTx := contextTransaction{ctx: ctx, tx: tx}
	bySession := make(map[string][]RemoteOriginRepositoryTouch)
	for _, touch := range touches {
		if len(touch.RepositoryTouches) == 0 {
			continue
		}
		storedID := prefix + touch.SessionID
		bySession[storedID] = append(bySession[storedID], touch)
	}
	sessionIDs := make([]string, 0, len(bySession))
	for id := range bySession {
		sessionIDs = append(sessionIDs, id)
	}
	slices.Sort(sessionIDs)

	updated := 0
	for _, sessionID := range sessionIDs {
		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM sessions WHERE id = ? AND deleted_at IS NULL`, sessionID,
		).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return updated, fmt.Errorf("checking session %s for origin touches: %w", sessionID, err)
		}

		sessionChanged := false
		for _, touch := range bySession[sessionID] {
			refs := SanitizeRemoteRepositoryTouches(touch.RepositoryTouches)
			if len(refs) == 0 {
				continue
			}
			var existingRaw sql.NullString
			err := tx.QueryRowContext(ctx, `
				SELECT t.repository_touches
				FROM tool_calls t
				JOIN messages m ON m.id = t.message_id
				WHERE t.session_id = ? AND m.ordinal = ?
				  AND COALESCE(t.tool_use_id, '') = ? AND COALESCE(t.call_index, 0) = ?
				LIMIT 1`,
				sessionID, touch.MessageOrdinal, touch.ToolUseID, touch.CallIndex,
			).Scan(&existingRaw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return updated, fmt.Errorf("reading existing tool call touches for %s: %w", sessionID, err)
			}
			if existingRaw.Valid && existingRaw.String != "" {
				saved, decErr := decodeRepositoryTouches(existingRaw.String)
				if decErr == nil && len(saved) > 0 {
					refs = MergeRepositoryTouchEvidence(saved, refs)
				}
			}
			value, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: refs})
			if err != nil {
				return updated, err
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE tool_calls
				SET repository_touches = ?
				WHERE session_id = ?
				  AND message_id IN (SELECT id FROM messages WHERE session_id = ? AND ordinal = ?)
				  AND COALESCE(tool_use_id, '') = ? AND COALESCE(call_index, 0) = ?
				  AND (repository_touches IS NULL OR repository_touches <> ?)`,
				value, sessionID, sessionID, touch.MessageOrdinal,
				touch.ToolUseID, touch.CallIndex, value,
			)
			if err != nil {
				return updated, fmt.Errorf("updating origin repository touches for %s: %w", sessionID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return updated, err
			}
			if n > 0 {
				sessionChanged = true
				updated += int(n)
			}
		}
		if sessionChanged {
			if err := enqueueArtifactExportTx(ctxTx, sessionID); err != nil {
				return updated, err
			}
		}
	}
	return updated, nil
}

func matchOriginPathIdentity(
	paths map[string]RemoteOriginPathIdentity,
	remotePath string,
) (RemoteOriginPathIdentity, bool) {
	if len(paths) == 0 {
		return RemoteOriginPathIdentity{}, false
	}
	clean := normalizeRemoteLookupPath(remotePath)
	if clean == "" {
		return RemoteOriginPathIdentity{}, false
	}
	if item, ok := paths[clean]; ok {
		return item, true
	}
	// Walk remote ancestors using lexical separator splitting so Windows or
	// Unix paths match regardless of the collector's host OS.
	cur := clean
	for {
		parent, ok := remoteParentPath(cur)
		if !ok {
			return RemoteOriginPathIdentity{}, false
		}
		if item, found := paths[parent]; found && item.IsGitRepo {
			return item, true
		}
		cur = parent
	}
}

func normalizeRemoteLookupPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	for len(p) > 1 && (strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`)) {
		if len(p) == 3 && p[1] == ':' {
			break
		}
		p = p[:len(p)-1]
	}
	return p
}

func remoteParentPath(p string) (string, bool) {
	idx := strings.LastIndexAny(p, `/\`)
	if idx < 0 {
		return "", false
	}
	if idx == 0 {
		if p == "/" {
			return "", false
		}
		return "/", true
	}
	if idx == 2 && p[1] == ':' {
		parent := p[:3]
		if parent == p {
			return "", false
		}
		return parent, true
	}
	return p[:idx], true
}
