package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// RemoteOriginSessionIdentity carries originating-machine project, working
// directory, Git remote, and worktree identity for one raw session.
type RemoteOriginSessionIdentity struct {
	SessionID            string                      `json:"session_id"`
	FilePath             string                      `json:"file_path,omitempty"`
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
	OriginIdentity       *export.ProjectIdentity     `json:"origin_identity,omitempty"`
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

// RemoteOriginCallLocations records remote path locations referenced by one
// mirrored tool call so idle catch-up on DB-less remotes can repair existing
// tool_calls.repository_touches rows after paths resolve.
type RemoteOriginCallLocations struct {
	SessionID      string
	MessageOrdinal int
	CallIndex      int
	ToolUseID      string
	Locations      []string
}

// LocalOriginMetadataCursor records the serving archive watermarks already
// observed by a collector.
type LocalOriginMetadataCursor struct {
	DatabaseID                 string
	AfterSnapshotRevision      int64
	AfterSessionChangeRevision int64
	AfterObservationRevision   int64
	AfterTouchID               int64
	AfterTouchChangeRevision   int64
}

// LocalOriginMetadataSnapshot holds originating-machine identity and touch
// records read from the local SQLite archive.
type LocalOriginMetadataSnapshot struct {
	Full                  bool
	UsageOnly             bool
	DatabaseID            string
	SnapshotRevision      int64
	SessionChangeRevision int64
	ObservationRevision   int64
	TouchID               int64
	TouchChangeRevision   int64
	Sessions              []RemoteOriginSessionIdentity
	SessionDeletes        []string
	PathIdentities        []RemoteOriginPathIdentity
	RepositoryTouches     []RemoteOriginRepositoryTouch
}

// RemoteOriginMetadataApply carries decoded origin identity updates to apply
// to already-imported sessions on a collector.
type RemoteOriginMetadataApply struct {
	SourceUsageOnly         bool
	AuthoritativeSessionIDs map[string]struct{}
	AuthoritativeFilePaths  map[string]struct{}
	Sessions                []RemoteOriginSessionIdentity
	PathIdentities          map[string]RemoteOriginPathIdentity
	RepositoryTouches       []RemoteOriginRepositoryTouch
	CallLocations           []RemoteOriginCallLocations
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
	snap := LocalOriginMetadataSnapshot{
		UsageOnly: db.usageOnlyStorage(),
	}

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
	hasSessionChanges := false
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) FROM session_origin_metadata_changes`,
	).Scan(&snap.SessionChangeRevision); err == nil {
		hasSessionChanges = true
	} else {
		snap.SessionChangeRevision = 0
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
	hasTouchChanges := false
	if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) FROM repository_touch_changes`,
	).Scan(&snap.TouchChangeRevision); err == nil {
		hasTouchChanges = true
	} else if err := reader.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(revision), 0) FROM conversation_tool_changes`,
	).Scan(&snap.TouchChangeRevision); err != nil {
		snap.TouchChangeRevision = 0
	}

	snap.Full = cursor.DatabaseID == "" || cursor.DatabaseID != dbID ||
		cursor.AfterSnapshotRevision < 0 || cursor.AfterSessionChangeRevision < 0 ||
		cursor.AfterObservationRevision < 0 ||
		cursor.AfterTouchID < 0 || cursor.AfterTouchChangeRevision < 0

	archiveID, archiveSalt, _ := reportingArchiveScope(ctx, reader)
	sourceScope := export.IdentityScope{
		ArchiveID:   archiveID,
		ArchiveSalt: archiveSalt,
	}

	if snap.Full {
		sessions, err := loadAllLocalOriginSessions(ctx, reader, localMachines, sourceScope)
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
	if snap.SnapshotRevision > cursor.AfterSnapshotRevision ||
		(hasSessionChanges && snap.SessionChangeRevision > cursor.AfterSessionChangeRevision) {
		sessions, deletes, err := loadDeltaLocalOriginSessions(
			ctx, reader, localMachines, sourceScope,
			cursor.AfterSnapshotRevision, snap.SnapshotRevision,
			hasSessionChanges, cursor.AfterSessionChangeRevision, snap.SessionChangeRevision,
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
			ctx, reader, localMachines,
			cursor.AfterTouchID, hasTouchChanges, cursor.AfterTouchChangeRevision,
			changedSessionIDs,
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

const originSessionSelectCols = `
	s.id,
	CASE WHEN s.agent = 'aider' THEN COALESCE(s.file_path, '') ELSE '' END,
	COALESCE(NULLIF(snap.machine, ''), COALESCE(NULLIF(s.machine, ''), 'local')),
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
	COALESCE(snap.observed_at, '')`

func loadAllLocalOriginSessions(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
	sourceScope export.IdentityScope,
) ([]RemoteOriginSessionIdentity, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	query := `
		SELECT` + originSessionSelectCols + `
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
	return scanOriginSessionIdentities(rows, sourceScope)
}

func loadDeltaLocalOriginSessions(
	ctx context.Context,
	reader *readerHandle,
	localMachines []string,
	sourceScope export.IdentityScope,
	afterSnapRev, throughSnapRev int64,
	hasSessionChanges bool,
	afterSessionRev, throughSessionRev int64,
) ([]RemoteOriginSessionIdentity, []string, error) {
	inClause := sqlInPlaceholders(len(localMachines))
	sessionIDSet := make(map[string]struct{})

	if throughSnapRev > afterSnapRev {
		if err := func() error {
			args := make([]any, 0, 2+len(localMachines))
			args = append(args, afterSnapRev, throughSnapRev)
			args = append(args, localMachineArgs(localMachines)...)
			rows, err := reader.QueryContext(ctx, `
				SELECT DISTINCT c.session_id
				FROM session_project_identity_snapshot_changes c
				JOIN sessions s ON s.id = c.session_id
				WHERE c.revision > ? AND c.revision <= ? AND c.deleted = 0
				  AND s.deleted_at IS NULL
				  AND COALESCE(s.machine, '') IN (`+inClause+`)`, args...)
			if err != nil {
				return fmt.Errorf("listing changed local origin snapshot ids: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning changed snapshot session id: %w", err)
				}
				sessionIDSet[id] = struct{}{}
			}
			return rows.Err()
		}(); err != nil {
			return nil, nil, err
		}
	}

	if hasSessionChanges && throughSessionRev > afterSessionRev {
		if err := func() error {
			args := make([]any, 0, 2+len(localMachines))
			args = append(args, afterSessionRev, throughSessionRev)
			args = append(args, localMachineArgs(localMachines)...)
			rows, err := reader.QueryContext(ctx, `
				SELECT DISTINCT c.session_id
				FROM session_origin_metadata_changes c
				JOIN sessions s ON s.id = c.session_id
				WHERE c.revision > ? AND c.revision <= ?
				  AND s.deleted_at IS NULL
				  AND COALESCE(s.machine, '') IN (`+inClause+`)`, args...)
			if err != nil {
				return fmt.Errorf("listing changed local origin session metadata ids: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning changed session metadata id: %w", err)
				}
				sessionIDSet[id] = struct{}{}
			}
			return rows.Err()
		}(); err != nil {
			return nil, nil, err
		}
	}

	var sessions []RemoteOriginSessionIdentity
	if len(sessionIDSet) > 0 {
		ids := make([]string, 0, len(sessionIDSet))
		for id := range sessionIDSet {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		if err := queryChunked(ids, func(chunk []string) error {
			placeholders := sqlInPlaceholders(len(chunk))
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			rows, err := reader.QueryContext(ctx, `
				SELECT`+originSessionSelectCols+`
				FROM sessions s
				LEFT JOIN session_project_identity_snapshots snap
				  ON snap.session_id = s.id
				WHERE s.id IN (`+placeholders+`)
				  AND s.deleted_at IS NULL
				ORDER BY s.id`, args...)
			if err != nil {
				return fmt.Errorf("loading changed local origin session identities: %w", err)
			}
			defer rows.Close()
			part, err := scanOriginSessionIdentities(rows, sourceScope)
			if err != nil {
				return err
			}
			sessions = append(sessions, part...)
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}

	var deletes []string
	if throughSnapRev > afterSnapRev {
		if err := func() error {
			delRows, err := reader.QueryContext(ctx, `
				SELECT DISTINCT c.session_id
				FROM session_project_identity_snapshot_changes c
				WHERE c.revision > ? AND c.revision <= ? AND c.deleted = 1
				  AND NOT EXISTS (
					SELECT 1 FROM session_project_identity_snapshots snap
					WHERE snap.session_id = c.session_id
				  )
				  AND NOT EXISTS (
					SELECT 1 FROM sessions s
					WHERE s.id = c.session_id AND s.deleted_at IS NULL
				  )
				ORDER BY c.session_id`, afterSnapRev, throughSnapRev)
			if err != nil {
				return fmt.Errorf("listing deleted local origin session identities: %w", err)
			}
			defer delRows.Close()
			for delRows.Next() {
				var id string
				if err := delRows.Scan(&id); err != nil {
					return fmt.Errorf("scanning deleted local origin session id: %w", err)
				}
				deletes = append(deletes, id)
			}
			return delRows.Err()
		}(); err != nil {
			return nil, nil, err
		}
	}
	return sessions, deletes, nil
}

func scanOriginSessionIdentities(
	rows *sql.Rows,
	sourceScope export.IdentityScope,
) ([]RemoteOriginSessionIdentity, error) {
	var out []RemoteOriginSessionIdentity
	for rows.Next() {
		var item RemoteOriginSessionIdentity
		var sourceMachine, worktreeRel, checkoutState, remoteRes string
		if err := rows.Scan(
			&item.SessionID,
			&item.FilePath,
			&sourceMachine,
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
		item.GitRemote = export.SanitizeGitRemoteForStorage(item.GitRemote)
		item.WorktreeRelationship = export.WorktreeRelationship(worktreeRel)
		item.CheckoutState = export.CheckoutState(checkoutState)
		item.RemoteResolution = export.ProjectResolution(remoteRes)
		// Preserve the source archive's opaque machine_root identity for
		// repositories without Git remotes so collector reporting exports
		// produce the same key for session fallback and tool-call touches.
		if item.GitRemote == "" &&
			(strings.TrimSpace(item.RootPath) != "" || strings.TrimSpace(item.RepositoryPath) != "") &&
			sourceScope.ArchiveID != "" && sourceScope.ArchiveSalt != "" {
			obs := export.ProjectIdentityObservation{
				SessionID:            item.SessionID,
				Project:              item.Project,
				Machine:              sourceMachine,
				RootPath:             item.RootPath,
				RepositoryPath:       item.RepositoryPath,
				WorktreeName:         item.WorktreeName,
				WorktreeRootPath:     item.WorktreeRootPath,
				WorktreeRelationship: item.WorktreeRelationship,
				CheckoutState:        item.CheckoutState,
				GitBranch:            item.GitBranch,
				RemoteResolution:     item.RemoteResolution,
				RemoteCandidateCount: item.RemoteCandidateCount,
			}
			ref := export.ResolveProjectReferenceFromObservation(obs, sourceScope)
			if ref.Identity != nil && ref.Identity.Kind == export.ProjectKindMachineRoot && ref.Identity.Key != "" {
				idCopy := *ref.Identity
				item.OriginIdentity = &idCopy
			}
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating local origin session identities: %w", err)
	}
	return out, nil
}

func encodeOriginProjectIdentity(id *export.ProjectIdentity) string {
	if id == nil || id.Kind != export.ProjectKindMachineRoot || id.Key == "" {
		return ""
	}
	b, err := json.Marshal(id)
	if err != nil {
		return ""
	}
	return string(b)
}

func decodeOriginProjectIdentity(raw string) *export.ProjectIdentity {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var id export.ProjectIdentity
	if err := json.Unmarshal([]byte(trimmed), &id); err != nil {
		return nil
	}
	if id.Kind != export.ProjectKindMachineRoot || id.Key == "" {
		return nil
	}
	return &id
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
		item.GitRemote = export.SanitizeGitRemoteForStorage(item.GitRemote)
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
	afterTouchID int64,
	hasTouchChanges bool,
	afterTouchChangeRev int64,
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
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}

	if afterTouchChangeRev >= 0 {
		table := "conversation_tool_changes"
		if hasTouchChanges {
			table = "repository_touch_changes"
		}
		args := make([]any, 0, 1+len(localMachines))
		args = append(args, afterTouchChangeRev)
		args = append(args, localMachineArgs(localMachines)...)
		if err := func() error {
			rows, err := reader.QueryContext(ctx, `
				SELECT DISTINCT c.session_id
				FROM `+table+` c
				JOIN sessions s ON s.id = c.session_id
				WHERE c.revision > ?
				  AND s.deleted_at IS NULL
				  AND COALESCE(s.machine, '') IN (`+inClause+`)`, args...)
			if err != nil {
				if !hasTouchChanges {
					return nil
				}
				return fmt.Errorf("listing changed repository touch sessions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scanning changed touch session id: %w", err)
				}
				sessionSet[id] = struct{}{}
			}
			return rows.Err()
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
		refs, err := decodeRepositoryTouches(raw)
		if err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			continue
		}
		// Keep RootKey intact on the wire only when needed to reconcile
		// local_repo -> git_remote upgrades; sanitize archive-local ancestor
		// lists and strip credentials on storage.
		cleaned := make([]export.ProjectReference, 0, len(refs))
		for _, ref := range refs {
			if ref.Identity == nil {
				continue
			}
			idCopy := *ref.Identity
			if idCopy.Kind == export.ProjectKindGitRemote && idCopy.NormalizedRemote != "" {
				if norm, ok := export.NormalizeGitRemote(idCopy.NormalizedRemote); ok {
					idCopy.NormalizedRemote = norm
				}
			}
			ref.Identity = &idCopy
			ref.LocalAncestorRootKeys = nil
			cleaned = append(cleaned, ref)
		}
		if len(cleaned) == 0 {
			continue
		}
		item.RepositoryTouches = cleaned
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating local origin repository touches: %w", err)
	}
	return out, nil
}

// normalizeRemoteRepositoryTouches clears archive-local ancestor root keys while
// retaining each reference's opaque checkout RootKey so later observations can
// still recognize local-to-remote upgrades on the collector. Artifact export
// strips git_remote RootKeys via decodeArtifactRepositoryTouches.
func normalizeRemoteRepositoryTouches(refs []export.ProjectReference) []export.ProjectReference {
	if len(refs) == 0 {
		return nil
	}
	out := make([]export.ProjectReference, 0, len(refs))
	for _, ref := range refs {
		if ref.Identity == nil {
			continue
		}
		idCopy := *ref.Identity
		if idCopy.Kind == export.ProjectKindGitRemote && idCopy.NormalizedRemote != "" {
			if norm, ok := export.NormalizeGitRemote(idCopy.NormalizedRemote); ok {
				idCopy.NormalizedRemote = norm
			}
		}
		ref.Identity = &idCopy
		ref.LocalAncestorRootKeys = nil
		out = append(out, ref)
	}
	return out
}

// MergeRemoteRepositoryTouchEvidence reconciles previously saved touch
// evidence on a collector with fresh origin-sourced evidence. Unlike
// MergeRepositoryTouchEvidence, it accepts git_remote references whose
// archive-local RootKey was omitted, upgrades machine_root entries when the
// same checkout gains a Git remote, and preserves attribution order and saved
// evidence for deleted checkouts.
func MergeRemoteRepositoryTouchEvidence(
	saved, incoming []export.ProjectReference,
) []export.ProjectReference {
	if len(incoming) == 0 {
		return normalizeRemoteRepositoryTouches(saved)
	}
	if len(saved) == 0 {
		return normalizeRemoteRepositoryTouches(incoming)
	}

	matched := make([]int, len(incoming))
	replaced := make([]bool, len(saved))

	sameCheckout := func(old, fresh export.ProjectReference) bool {
		if old.Identity == nil || fresh.Identity == nil {
			return false
		}
		if old.Identity.RootKey != "" && fresh.Identity.RootKey != "" &&
			old.Identity.RootKey == fresh.Identity.RootKey {
			return true
		}
		if old.Identity.Key != "" && old.Identity.Key == fresh.Identity.Key {
			return true
		}
		if old.Identity.NormalizedRemote != "" &&
			old.Identity.NormalizedRemote == fresh.Identity.NormalizedRemote {
			return true
		}
		return false
	}

	for i, old := range saved {
		if old.Identity == nil {
			continue
		}
		for _, exact := range []bool{true, false} {
			for j, fresh := range incoming {
				if matched[j] != 0 || fresh.Identity == nil {
					continue
				}
				hit := sameCheckout(old, fresh)
				if !exact {
					hit = old.Identity.RootKey != "" &&
						slices.Contains(fresh.LocalAncestorRootKeys, old.Identity.RootKey)
				}
				if hit {
					matched[j], replaced[i] = i+1, true
					break
				}
			}
			if replaced[i] {
				break
			}
		}
	}

	var result []export.ProjectReference
	next := 0
	if !slices.ContainsFunc(matched, func(idx int) bool { return idx != 0 }) {
		result = append(result, saved...)
		next = len(saved)
	}
	for i, fresh := range incoming {
		if fresh.Identity == nil {
			continue
		}
		parentOfSaved := fresh.Identity.RootKey != "" && slices.ContainsFunc(saved, func(old export.ProjectReference) bool {
			return slices.Contains(old.LocalAncestorRootKeys, fresh.Identity.RootKey)
		})
		if matched[i] != 0 || !parentOfSaved {
			for next < len(saved) && next < matched[i]-1 {
				if !replaced[next] {
					result = append(result, saved[next])
				}
				next++
			}
			result = append(result, fresh)
		}
	}
	for ; next < len(saved); next++ {
		if !replaced[next] {
			result = append(result, saved[next])
		}
	}
	return normalizeRemoteRepositoryTouches(result)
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
	if len(apply.Sessions) == 0 && len(apply.PathIdentities) == 0 &&
		len(apply.RepositoryTouches) == 0 && len(apply.CallLocations) == 0 {
		return 0, nil
	}
	prefix := host + "~"
	collectorMappings, err := db.ListActiveWorktreeProjectMappings(ctx, host)
	if err != nil {
		return 0, fmt.Errorf("loading collector worktree mappings for %s: %w", host, err)
	}

	usageOnly := db.usageOnlyStorage()
	updated := 0
	err = db.Update(ctx, func(tx *sql.Tx) error {
		assigned, err := loadAssignedProjectsInTx(ctx, tx, host)
		if err != nil {
			return err
		}

		// Protect every session that has authoritative per-session origin
		// identity on the source (even when absent from this incremental
		// delta) so path-level fallback never rewrites historical remotes.
		handled := make(map[string]struct{}, len(apply.Sessions)+len(apply.AuthoritativeSessionIDs))
		for rawID := range apply.AuthoritativeSessionIDs {
			handled[prefix+rawID] = struct{}{}
		}
		handledFilePaths := make(map[string]struct{}, len(apply.AuthoritativeFilePaths)*2)
		for fp := range apply.AuthoritativeFilePaths {
			trimmed := strings.TrimSpace(fp)
			if trimmed == "" {
				continue
			}
			handledFilePaths[host+":"+trimmed] = struct{}{}
			handledFilePaths[host+":"+strings.ReplaceAll(trimmed, `\`, "/")] = struct{}{}
		}

		// 1. Apply per-session authoritative snapshots.
		for _, item := range apply.Sessions {
			storedID, err := resolveCollectorSessionIDTx(ctx, tx, host, prefix, item.SessionID, item.FilePath)
			if err != nil {
				return err
			}
			if storedID == "" {
				continue
			}
			handled[storedID] = struct{}{}
			changed, err := applyOriginSessionTx(ctx, tx, host, storedID, item, true, assigned, collectorMappings)
			if err != nil {
				return err
			}
			if changed {
				updated++
			}
		}

		// 2. Apply path-level identities to existing sessions for host not
		// already covered by an authoritative per-session snapshot.
		if len(apply.PathIdentities) > 0 {
			type candidate struct {
				id, project, cwd, filePath, existingNormRemote string
			}
			candidates, err := func() ([]candidate, error) {
				rows, err := tx.QueryContext(ctx, `
					SELECT s.id, s.project, COALESCE(s.cwd, ''), COALESCE(s.file_path, ''),
					       COALESCE(snap.normalized_remote, '')
					FROM sessions s
					LEFT JOIN session_project_identity_snapshots snap
					  ON snap.session_id = s.id
					WHERE s.machine = ? AND s.deleted_at IS NULL AND TRIM(COALESCE(s.cwd, '')) != ''`, host)
				if err != nil {
					return nil, fmt.Errorf("listing host sessions for path origin metadata: %w", err)
				}
				defer rows.Close()
				var out []candidate
				for rows.Next() {
					var c candidate
					if err := rows.Scan(&c.id, &c.project, &c.cwd, &c.filePath, &c.existingNormRemote); err != nil {
						return nil, fmt.Errorf("scanning host session for path origin metadata: %w", err)
					}
					if _, ok := handled[c.id]; ok {
						continue
					}
					if c.filePath != "" {
						if _, ok := handledFilePaths[c.filePath]; ok {
							continue
						}
						if _, ok := handledFilePaths[strings.ReplaceAll(c.filePath, `\`, "/")]; ok {
							continue
						}
					}
					out = append(out, c)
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
				// Never let a newer path-level fallback overwrite a session
				// that already captured a different resolved Git remote.
				if c.existingNormRemote != "" {
					nextNorm, normOK := export.NormalizeGitRemote(pathID.GitRemote)
					if !normOK || nextNorm != c.existingNormRemote {
						continue
					}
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
				changed, err := applyOriginSessionTx(ctx, tx, host, c.id, synth, false, assigned, collectorMappings)
				if err != nil {
					return err
				}
				if changed {
					updated++
				}
			}
		}

		// 3. Synthesize tool-call touches from DB-less mirror call locations
		// using resolved path identities so idle catch-up repairs existing calls.
		allTouches := apply.RepositoryTouches
		if len(apply.CallLocations) > 0 && len(apply.PathIdentities) > 0 {
			archiveID, archiveSalt, scopeErr := reportingArchiveScope(ctx, tx)
			if scopeErr == nil {
				scope := export.IdentityScope{
					ArchiveID:   archiveID,
					ArchiveSalt: archiveSalt,
					MachineID:   host,
				}
				synthesized := synthesizeTouchesFromCallLocations(
					host, apply.CallLocations, apply.PathIdentities, collectorMappings, scope,
				)
				if len(synthesized) > 0 {
					allTouches = append(slices.Clone(allTouches), synthesized...)
				}
			}
		}

		// 4. Apply tool-call repository touches to existing sessions.
		if len(allTouches) > 0 {
			var archiveSalt string
			if usageOnly {
				_, archiveSalt, _ = reportingArchiveScope(ctx, tx)
			}
			touchUpdated, err := applyOriginTouchesTx(
				ctx, tx, prefix, allTouches, usageOnly, apply.SourceUsageOnly, archiveSalt,
			)
			if err != nil {
				return err
			}
			updated += touchUpdated
		}
		return nil
	})
	return updated, err
}

func resolveCollectorSessionIDTx(
	ctx context.Context,
	tx *sql.Tx,
	host, prefix, rawSessionID, originFilePath string,
) (string, error) {
	storedID := prefix + rawSessionID
	var found string
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM sessions WHERE id = ? AND machine = ? AND deleted_at IS NULL`,
		storedID, host,
	).Scan(&found)
	if err == nil {
		return found, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("looking up remote session %s: %w", storedID, err)
	}
	originFilePath = strings.TrimSpace(originFilePath)
	if originFilePath == "" {
		return "", nil
	}
	// Providers such as Aider hash the rewritten host-prefixed history path
	// when computing the collector's session ID. Fall back to matching the
	// rewritten remote file_path stored on the collector.
	candidates := []string{host + ":" + originFilePath}
	if slashed := strings.ReplaceAll(originFilePath, `\`, "/"); slashed != originFilePath {
		candidates = append(candidates, host+":"+slashed)
	}
	if native := filepath.ToSlash(originFilePath); native != originFilePath && !slices.Contains(candidates, host+":"+native) {
		candidates = append(candidates, host+":"+native)
	}
	for _, fp := range candidates {
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM sessions WHERE machine = ? AND file_path = ? AND deleted_at IS NULL LIMIT 1`,
			host, fp,
		).Scan(&found)
		if err == nil {
			return found, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("looking up remote session by path %s: %w", fp, err)
		}
	}
	return "", nil
}

func synthesizeTouchesFromCallLocations(
	host string,
	calls []RemoteOriginCallLocations,
	paths map[string]RemoteOriginPathIdentity,
	collectorMappings []WorktreeProjectMapping,
	scope export.IdentityScope,
) []RemoteOriginRepositoryTouch {
	noFS := parser.WithoutFilesystemProjectDiscovery(context.Background())
	var out []RemoteOriginRepositoryTouch
	for _, call := range calls {
		refs := make([]export.ProjectReference, 0, len(call.Locations))
		for _, loc := range call.Locations {
			pathID, ok := matchOriginPathIdentity(paths, loc)
			if !ok || !pathID.IsGitRepo {
				continue
			}
			project := strings.TrimSpace(pathID.Project)
			if project == "" {
				project = parser.ExtractProjectFromCwdWithBranchContext(noFS, pathID.RootPath, pathID.GitBranch)
			}
			if len(collectorMappings) > 0 {
				if mapped, matched := ResolveWorktreeProjectFromSortedMappings(collectorMappings, pathID.RootPath, project); matched {
					project = mapped
				}
			}
			obs := export.ProjectIdentityObservation{
				Project:              project,
				Machine:              host,
				RootPath:             pathID.RootPath,
				GitRemote:            export.SanitizeGitRemoteForStorage(pathID.GitRemote),
				GitRemoteName:        pathID.GitRemoteName,
				RepositoryPath:       pathID.RepositoryPath,
				WorktreeName:         pathID.WorktreeName,
				WorktreeRootPath:     pathID.WorktreeRootPath,
				WorktreeRelationship: pathID.WorktreeRelationship,
				CheckoutState:        pathID.CheckoutState,
				GitBranch:            pathID.GitBranch,
				RemoteResolution:     pathID.RemoteResolution,
				RemoteCandidateCount: pathID.RemoteCandidateCount,
				ObservedAt:           time.Now().UTC(),
			}
			ref, ok := export.RepositoryTouchReference(obs, scope)
			if !ok || ref.Identity == nil {
				continue
			}
			if ref.Identity.Kind == export.ProjectKindGitRemote {
				original := export.ResolveProjectReferenceFromObservation(obs, scope)
				if original.Identity != nil {
					ref.Identity.RootKey = original.Identity.RootKey
				}
			}
			if n := len(refs); n > 0 &&
				refs[n-1].Identity != nil &&
				refs[n-1].Identity.Key == ref.Identity.Key &&
				refs[n-1].Identity.RootKey == ref.Identity.RootKey {
				continue
			}
			refs = append(refs, ref)
		}
		if len(refs) == 0 {
			continue
		}
		out = append(out, RemoteOriginRepositoryTouch{
			SessionID:         call.SessionID,
			MessageOrdinal:    call.MessageOrdinal,
			CallIndex:         call.CallIndex,
			ToolUseID:         call.ToolUseID,
			RepositoryTouches: refs,
		})
	}
	return out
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
	authoritative bool,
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
	if authoritative {
		nextCwd = strings.TrimSpace(item.Cwd)
	} else if nextCwd == "" && strings.TrimSpace(item.Cwd) != "" {
		nextCwd = strings.TrimSpace(item.Cwd)
	}
	// Preserve the unmapped source project for session_project_identity_snapshots
	// so removing a collector worktree mapping or assignment later restores the
	// source project instead of retaining a stale receiver override.
	originProject := strings.TrimSpace(item.Project)
	nextProject := curProject
	if manual, hasManual := assigned[storedID]; hasManual {
		nextProject = manual
	} else {
		baseProject := originProject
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
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET project = ?,
				cwd = ?,
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ?`,
			nextProject, nextCwd, storedID,
		); err != nil {
			return false, fmt.Errorf("updating remote session %s metadata: %w", storedID, err)
		}
		changed = true
	}

	if nextProject == "" {
		if changed {
			if err := enqueueArtifactExportTx(contextTransaction{ctx: ctx, tx: tx}, storedID); err != nil {
				return changed, err
			}
		}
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
	baseObs := export.ProjectIdentityObservation{
		SessionID:            storedID,
		Project:              nextProject,
		Machine:              host,
		RootPath:             rootPath,
		GitRemote:            export.SanitizeGitRemoteForStorage(item.GitRemote),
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
		OriginIdentity:       item.OriginIdentity,
	}

	// Preserve parser-recorded git remote if the collector already captured one
	// (for example Codex git.repository_url) and the origin snapshot lacks one.
	var existingRecordedRemote, existingProject, existingRoot, existingRemote string
	var existingRepoPath, existingWorktreeRel, existingResolution, existingOriginIdentity string
	snapErr := tx.QueryRowContext(ctx, `
		SELECT project, root_path, git_remote, COALESCE(recorded_git_remote, ''),
		       repository_path, worktree_relationship, remote_resolution,
		       COALESCE(origin_identity_json, '')
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, storedID,
	).Scan(&existingProject, &existingRoot, &existingRemote, &existingRecordedRemote,
		&existingRepoPath, &existingWorktreeRel, &existingResolution, &existingOriginIdentity)
	hasExisting := snapErr == nil
	if snapErr != nil && !errors.Is(snapErr, sql.ErrNoRows) {
		return changed, fmt.Errorf("reading existing snapshot for %s: %w", storedID, snapErr)
	}
	if baseObs.GitRemote == "" && strings.TrimSpace(existingRecordedRemote) != "" {
		baseObs = export.WithRecordedGitRemote(baseObs, existingRecordedRemote)
	}

	// Aggregate observations use the effective receiver project; immutable
	// per-session snapshots preserve the unmapped origin project.
	normalizedObs, err := normalizeProjectIdentityObservation(baseObs)
	if err != nil {
		return changed, err
	}
	snapshotProject := originProject
	if snapshotProject == "" {
		snapshotProject = existingProject
	}
	if snapshotProject == "" {
		snapshotProject = nextProject
	}
	snapObs := baseObs
	snapObs.Project = snapshotProject
	normalizedSnap, err := normalizeProjectIdentityObservation(snapObs)
	if err != nil {
		return changed, err
	}

	originIdentityJSON := ""
	if normalizedSnap.GitRemote == "" {
		originIdentityJSON = encodeOriginProjectIdentity(item.OriginIdentity)
	}

	// Skip no-op snapshot rewrites when every meaningful field already matches.
	if hasExisting &&
		existingProject == normalizedSnap.Project &&
		existingRoot == normalizedSnap.RootPath &&
		existingRemote == normalizedSnap.GitRemote &&
		existingRepoPath == normalizedSnap.RepositoryPath &&
		existingWorktreeRel == string(normalizedSnap.WorktreeRelationship) &&
		existingResolution == string(normalizedSnap.RemoteResolution) &&
		existingOriginIdentity == originIdentityJSON {
		if changed {
			if err := upsertProjectIdentityObservationExec(
				ctx, tx, func(ctx context.Context, query string, args ...any) rowScanner {
					return tx.QueryRowContext(ctx, query, args...)
				}, normalizedObs,
			); err != nil {
				return changed, fmt.Errorf("upserting origin project identity observation for %s: %w", storedID, err)
			}
			if curProject != normalizedObs.Project {
				if err := reconcileProjectIdentityAggregateKeyExec(
					ctx, tx, host, existingRoot, existingRemote,
					[]string{existingProject, curProject, normalizedObs.Project},
				); err != nil {
					return changed, fmt.Errorf("reconciling previous origin identity aggregate for %s: %w", storedID, err)
				}
			}
			if err := enqueueArtifactExportTx(contextTransaction{ctx: ctx, tx: tx}, storedID); err != nil {
				return changed, err
			}
		}
		return changed, nil
	}

	recordedRemote := existingRecordedRemote
	if normalizedSnap.SourceRecorded && normalizedSnap.GitRemote != "" {
		recordedRemote = normalizedSnap.GitRemote
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_project_identity_snapshots (
			session_id, project, machine, root_path, git_remote,
			git_remote_name, recorded_git_remote, repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key, origin_identity_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
			key = excluded.key,
			origin_identity_json = excluded.origin_identity_json`,
		normalizedSnap.SessionID, normalizedSnap.Project, normalizedSnap.Machine, normalizedSnap.RootPath,
		normalizedSnap.GitRemote, normalizedSnap.GitRemoteName, recordedRemote, normalizedSnap.RepositoryPath,
		normalizedSnap.WorktreeName, normalizedSnap.WorktreeRootPath, normalizedSnap.WorktreeRelationship,
		normalizedSnap.CheckoutState, normalizedSnap.GitBranch, normalizedSnap.RemoteResolution,
		normalizedSnap.RemoteCandidateCount, normalizedSnap.ObservedAt.UTC().Format(time.RFC3339Nano),
		normalizedSnap.NormalizedRemote, normalizedSnap.KeySource, normalizedSnap.Key, originIdentityJSON,
	); err != nil {
		return changed, fmt.Errorf("upserting origin identity snapshot for %s: %w", storedID, err)
	}

	if err := upsertProjectIdentityObservationExec(
		ctx, tx, func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		}, normalizedObs,
	); err != nil {
		return changed, fmt.Errorf("upserting origin project identity observation for %s: %w", storedID, err)
	}

	if hasExisting && (existingProject != normalizedSnap.Project ||
		curProject != normalizedObs.Project ||
		existingRoot != normalizedSnap.RootPath ||
		existingRemote != normalizedSnap.GitRemote) {
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, host, existingRoot, existingRemote,
			[]string{existingProject, curProject, normalizedObs.Project, normalizedSnap.Project},
		); err != nil {
			return changed, fmt.Errorf("reconciling previous origin identity aggregate for %s: %w", storedID, err)
		}
	}
	if err := enqueueArtifactExportTx(contextTransaction{ctx: ctx, tx: tx}, storedID); err != nil {
		return true, err
	}
	return true, nil
}

type touchCallRowMatch struct {
	rowID       int64
	existingRaw string
}

func findCollectorTouchCallRowTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	touch RemoteOriginRepositoryTouch,
	originIDCount int,
	originPosCount int,
	collectorUsageOnly bool,
	sourceUsageOnly bool,
	archiveSalt string,
) (touchCallRowMatch, bool, error) {
	candidateIDs := []string{touch.ToolUseID}
	if collectorUsageOnly && touch.ToolUseID != "" && archiveSalt != "" {
		hashed := usageRepositoryTouchKey(touch.ToolUseID, sessionID, archiveSalt)
		if hashed != "" && hashed != touch.ToolUseID {
			candidateIDs = append(candidateIDs, hashed)
		}
	}

	// 1. Exact (ordinal, call_index, tool_use_id) match (checking both raw and
	// collector-salted usage-only tool_use_id).
	for _, cid := range candidateIDs {
		var rowID int64
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT t.id, t.repository_touches
			FROM tool_calls t
			JOIN messages m ON m.id = t.message_id
			WHERE t.session_id = ? AND m.ordinal = ?
			  AND COALESCE(t.tool_use_id, '') = ? AND COALESCE(t.call_index, 0) = ?
			LIMIT 1`,
			sessionID, touch.MessageOrdinal, cid, touch.CallIndex,
		).Scan(&rowID, &raw)
		if err == nil {
			return touchCallRowMatch{rowID: rowID, existingRaw: raw.String}, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return touchCallRowMatch{}, false, fmt.Errorf("matching tool call by position and id: %w", err)
		}
	}

	// 2. Fallback to unique (tool_use_id, call_index) across shifted message
	// ordinals (for example Codex conversation branch divergence).
	if touch.ToolUseID != "" && originIDCount == 1 {
		for _, cid := range candidateIDs {
			matches, err := func() ([]touchCallRowMatch, error) {
				rows, err := tx.QueryContext(ctx, `
					SELECT t.id, COALESCE(t.repository_touches, '')
					FROM tool_calls t
					WHERE t.session_id = ?
					  AND COALESCE(t.tool_use_id, '') = ?
					  AND COALESCE(t.call_index, 0) = ?
					LIMIT 2`,
					sessionID, cid, touch.CallIndex,
				)
				if err != nil {
					return nil, fmt.Errorf("matching tool call by unique id: %w", err)
				}
				defer rows.Close()
				var out []touchCallRowMatch
				for rows.Next() {
					var m touchCallRowMatch
					if err := rows.Scan(&m.rowID, &m.existingRaw); err != nil {
						return nil, err
					}
					out = append(out, m)
				}
				return out, rows.Err()
			}()
			if err != nil {
				return touchCallRowMatch{}, false, err
			}
			if len(matches) == 1 {
				return matches[0], true, nil
			}
		}
	}

	// 3. Fallback to unambiguous (ordinal, call_index) position when archives
	// hash tool_use_id differently (usage-only archives) or omit tool_use_id.
	sourceOpaque := sourceUsageOnly || strings.HasPrefix(touch.ToolUseID, repositoryTouchKeyPrefix)
	if originPosCount == 1 && (collectorUsageOnly || sourceOpaque || touch.ToolUseID == "") {
		matches, err := func() ([]touchCallRowMatch, error) {
			rows, err := tx.QueryContext(ctx, `
				SELECT t.id, COALESCE(t.repository_touches, ''), COALESCE(t.tool_use_id, '')
				FROM tool_calls t
				JOIN messages m ON m.id = t.message_id
				WHERE t.session_id = ? AND m.ordinal = ? AND COALESCE(t.call_index, 0) = ?
				LIMIT 2`,
				sessionID, touch.MessageOrdinal, touch.CallIndex,
			)
			if err != nil {
				return nil, fmt.Errorf("matching tool call by unambiguous position: %w", err)
			}
			defer rows.Close()
			var out []touchCallRowMatch
			rowCount := 0
			for rows.Next() {
				rowCount++
				var m touchCallRowMatch
				var storedID string
				if err := rows.Scan(&m.rowID, &m.existingRaw, &storedID); err != nil {
					return nil, err
				}
				if !sourceOpaque && storedID != "" && touch.ToolUseID != "" && !slices.Contains(candidateIDs, storedID) {
					continue
				}
				out = append(out, m)
			}
			if rowCount > 1 {
				return nil, rows.Err()
			}
			return out, rows.Err()
		}()
		if err != nil {
			return touchCallRowMatch{}, false, err
		}
		if len(matches) == 1 {
			return matches[0], true, nil
		}
	}

	return touchCallRowMatch{}, false, nil
}

func insertUsageOriginTouchCallTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	touch RemoteOriginRepositoryTouch,
	sourceUsageOnly bool,
	archiveSalt string,
	encoded any,
) (bool, error) {
	msgIDs, err := func() ([]int64, error) {
		rows, err := tx.QueryContext(ctx, `
			SELECT id
			FROM messages
			WHERE session_id = ? AND ordinal = ?
			LIMIT 2`,
			sessionID, touch.MessageOrdinal,
		)
		if err != nil {
			return nil, fmt.Errorf("finding message for usage origin touch: %w", err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	}()
	if err != nil {
		return false, err
	}
	if len(msgIDs) != 1 {
		return false, nil
	}
	msgID := msgIDs[0]
	var existing int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM tool_calls
		WHERE message_id = ? AND COALESCE(call_index, 0) = ?`,
		msgID, touch.CallIndex,
	).Scan(&existing); err != nil {
		return false, fmt.Errorf("checking existing usage tool call: %w", err)
	}
	if existing > 0 {
		return false, nil
	}
	var toolUseID string
	if !sourceUsageOnly && touch.ToolUseID != "" && !strings.HasPrefix(touch.ToolUseID, repositoryTouchKeyPrefix) && archiveSalt != "" {
		toolUseID = usageRepositoryTouchKey(touch.ToolUseID, sessionID, archiveSalt)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tool_calls (
			message_id, session_id, tool_name, category, tool_use_id,
			call_index, repository_touches
		) VALUES (?, ?, '', '', ?, ?, ?)`,
		msgID, sessionID, nilIfEmpty(toolUseID), touch.CallIndex, encoded,
	); err != nil {
		return false, fmt.Errorf("inserting usage origin repository touch: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE messages SET has_tool_use = 1 WHERE id = ? AND has_tool_use = 0`,
		msgID,
	); err != nil {
		return false, fmt.Errorf("marking message has_tool_use for usage origin touch: %w", err)
	}
	return true, nil
}

func applyOriginTouchesTx(
	ctx context.Context,
	tx *sql.Tx,
	prefix string,
	touches []RemoteOriginRepositoryTouch,
	collectorUsageOnly bool,
	sourceUsageOnly bool,
	archiveSalt string,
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

	type idKey struct {
		toolUseID string
		callIndex int
	}
	type posKey struct {
		ordinal   int
		callIndex int
	}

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

		items := bySession[sessionID]
		idCounts := make(map[idKey]int, len(items))
		posCounts := make(map[posKey]int, len(items))
		for _, touch := range items {
			if touch.ToolUseID != "" {
				idCounts[idKey{touch.ToolUseID, touch.CallIndex}]++
			}
			posCounts[posKey{touch.MessageOrdinal, touch.CallIndex}]++
		}

		sessionChanged := false
		for _, touch := range items {
			if len(touch.RepositoryTouches) == 0 {
				continue
			}
			match, ok, err := findCollectorTouchCallRowTx(
				ctx, tx, sessionID, touch,
				idCounts[idKey{touch.ToolUseID, touch.CallIndex}],
				posCounts[posKey{touch.MessageOrdinal, touch.CallIndex}],
				collectorUsageOnly, sourceUsageOnly, archiveSalt,
			)
			if err != nil {
				return updated, err
			}
			if !ok {
				if collectorUsageOnly && posCounts[posKey{touch.MessageOrdinal, touch.CallIndex}] == 1 {
					merged := normalizeRemoteRepositoryTouches(touch.RepositoryTouches)
					if len(merged) == 0 {
						continue
					}
					value, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: merged})
					if err != nil {
						return updated, err
					}
					inserted, err := insertUsageOriginTouchCallTx(
						ctx, tx, sessionID, touch, sourceUsageOnly, archiveSalt, value,
					)
					if err != nil {
						return updated, err
					}
					if inserted {
						sessionChanged = true
						updated++
					}
				}
				continue
			}
			var saved []export.ProjectReference
			if match.existingRaw != "" {
				if dec, decErr := decodeRepositoryTouches(match.existingRaw); decErr == nil {
					saved = dec
				}
			}
			merged := MergeRemoteRepositoryTouchEvidence(saved, touch.RepositoryTouches)
			if len(merged) == 0 {
				continue
			}
			value, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: merged})
			if err != nil {
				return updated, err
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE tool_calls
				SET repository_touches = ?
				WHERE id = ?
				  AND (repository_touches IS NULL OR repository_touches <> ?)`,
				value, match.rowID, value,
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
