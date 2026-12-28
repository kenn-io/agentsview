package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
)

const remoteOriginMetadataCursorPrefix = "remote_origin_metadata_cursor:"

// RemoteOriginSessionIdentity carries originating-machine project and Git
// repository identity recorded in the remote host's archive for one local
// session.
type RemoteOriginSessionIdentity struct {
	SessionID            string                      `json:"session_id"`
	FilePath             string                      `json:"file_path,omitempty"`
	Project              string                      `json:"project"`
	RootPath             string                      `json:"root_path,omitempty"`
	GitRemote            string                      `json:"git_remote,omitempty"`
	GitRemoteName        string                      `json:"git_remote_name,omitempty"`
	RecordedGitRemote    string                      `json:"recorded_git_remote,omitempty"`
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

// HasIdentity reports whether the remote snapshot carries repository, worktree,
// or recorded-remote evidence beyond a bare unresolved directory label.
func (s RemoteOriginSessionIdentity) HasIdentity() bool {
	return s.RemoteResolution == export.ProjectResolutionResolved ||
		s.RemoteResolution == export.ProjectResolutionAmbiguous ||
		strings.TrimSpace(s.GitRemote) != "" ||
		strings.TrimSpace(s.RecordedGitRemote) != "" ||
		strings.TrimSpace(s.WorktreeRootPath) != "" ||
		strings.TrimSpace(s.RepositoryPath) != ""
}

// RemoteOriginMetadataCursor tracks the remote archive database identity and
// project-identity publication revision already applied on the collector.
type RemoteOriginMetadataCursor struct {
	DatabaseID string `json:"database_id,omitempty"`
	Revision   int64  `json:"revision"`
	// TargetDirs identifies the directories the remote served when the
	// collector saved this cursor. Only the collector sets it.
	TargetDirs string `json:"target_dirs,omitempty"`
}

// RemoteOriginMetadataSnapshot is one full or incremental export of local
// session project identities from a remote archive.
type RemoteOriginMetadataSnapshot struct {
	Available  bool                          `json:"available"`
	DatabaseID string                        `json:"database_id,omitempty"`
	Revision   int64                         `json:"revision"`
	Full       bool                          `json:"full,omitempty"`
	Sessions   []RemoteOriginSessionIdentity `json:"sessions,omitempty"`
	// TargetDirs is saved with the cursor when the collector applies the
	// snapshot. The remote never sends it.
	TargetDirs string `json:"-"`
}

// LoadLocalOriginMetadata exports originating-machine session identity snapshots
// owned by this archive for remote sync collectors.
func (db *DB) LoadLocalOriginMetadata(
	ctx context.Context,
	after RemoteOriginMetadataCursor,
	extraLocalMachines []string,
) (RemoteOriginMetadataSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("beginning origin metadata read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return loadLocalOriginMetadataTx(ctx, tx, after, extraLocalMachines)
}

// LoadLocalOriginMetadataFromPath reads originating-machine session identity
// snapshots directly from path without creating or migrating the database.
// Missing, empty, or pre-snapshot archives return Available=false with nil error.
func LoadLocalOriginMetadataFromPath(
	ctx context.Context,
	path string,
	after RemoteOriginMetadataCursor,
	extraLocalMachines []string,
) (RemoteOriginMetadataSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return RemoteOriginMetadataSnapshot{}, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RemoteOriginMetadataSnapshot{}, nil
		}
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("checking origin metadata database: %w", err)
	}
	if info.IsDir() || info.Size() == 0 {
		return RemoteOriginMetadataSnapshot{}, nil
	}
	conn, err := sql.Open(sqliteArchiveDriverName, makeDSN(path, true))
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("opening origin metadata database: %w", err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetMaxOpenConns(1)
	if _, err := conn.ExecContext(ctx, `PRAGMA query_only = ON`); err != nil {
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("enabling read-only query mode: %w", err)
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("beginning origin metadata read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return loadLocalOriginMetadataTx(ctx, tx, after, extraLocalMachines)
}

func loadLocalOriginMetadataTx(
	ctx context.Context,
	tx *sql.Tx,
	after RemoteOriginMetadataCursor,
	extraLocalMachines []string,
) (RemoteOriginMetadataSnapshot, error) {
	hasSessions, err := txHasTable(ctx, tx, "sessions")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	hasSnapshots, err := txHasTable(ctx, tx, "session_project_identity_snapshots")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	if !hasSessions || !hasSnapshots {
		return RemoteOriginMetadataSnapshot{}, nil
	}

	hasArchiveMeta, err := txHasTable(ctx, tx, "archive_metadata")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	hasPGState, err := txHasTable(ctx, tx, "pg_sync_state")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	hasSnapshotChanges, err := txHasTable(ctx, tx, "session_project_identity_snapshot_changes")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	hasRecordedRemote, err := txHasColumn(ctx, tx, "session_project_identity_snapshots", "recorded_git_remote")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	hasDeletedAt, err := txHasColumn(ctx, tx, "sessions", "deleted_at")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	hasFilePath, err := txHasColumn(ctx, tx, "sessions", "file_path")
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}

	var databaseID string
	var currentRev int64
	if hasArchiveMeta {
		databaseID, err = readArchiveMetadataFallbackTx(
			ctx, tx, archiveMetadataDatabaseIDKey, archiveMetadataArchiveIDKey,
		)
		if err != nil {
			return RemoteOriginMetadataSnapshot{}, err
		}
		currentRev, err = readArchiveMetadataInt64Tx(ctx, tx, archiveMetadataProjectIdentityRevisionKey)
		if err != nil {
			return RemoteOriginMetadataSnapshot{}, err
		}
	}

	afterDBID := strings.TrimSpace(after.DatabaseID)
	full := after.Revision <= 0 ||
		databaseID == "" ||
		afterDBID == "" ||
		afterDBID != databaseID ||
		after.Revision > currentRev ||
		!hasSnapshotChanges

	snap := RemoteOriginMetadataSnapshot{
		Available:  true,
		DatabaseID: databaseID,
		Revision:   currentRev,
		Full:       full,
	}
	if !full && after.Revision == currentRev {
		return snap, nil
	}

	localMachines, err := loadLocalOriginMachineKeysTx(ctx, tx, hasPGState, extraLocalMachines)
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, err
	}
	recordedExpr := "''"
	recordedFilter := ""
	if hasRecordedRemote {
		recordedExpr = "s.recorded_git_remote"
		recordedFilter = " OR TRIM(s.recorded_git_remote) != ''"
	}
	filePathExpr := "''"
	if hasFilePath {
		filePathExpr = "COALESCE(owner.file_path, '')"
	}
	deletedClause := ""
	if hasDeletedAt {
		deletedClause = " AND owner.deleted_at IS NULL"
	}

	machinePlaceholders := strings.Repeat("?,", len(localMachines))
	machinePlaceholders = strings.TrimSuffix(machinePlaceholders, ",")

	var query string
	args := make([]any, 0, len(localMachines)*2+2)
	if full {
		query = `
			SELECT s.session_id, ` + filePathExpr + `, s.project, s.root_path,
				s.git_remote, s.git_remote_name, ` + recordedExpr + `,
				s.repository_path, s.worktree_name, s.worktree_root_path,
				s.worktree_relationship, s.checkout_state, s.git_branch,
				s.remote_resolution, s.remote_candidate_count, s.observed_at
			FROM session_project_identity_snapshots s
			JOIN sessions owner ON owner.id = s.session_id` + deletedClause + `
			WHERE s.session_id NOT LIKE '%~%'
			  AND owner.machine IN (` + machinePlaceholders + `)
			  AND s.machine IN (` + machinePlaceholders + `)
			  AND (
				s.remote_resolution IN ('resolved', 'ambiguous')
				OR TRIM(s.git_remote) != ''
				OR TRIM(s.worktree_root_path) != ''
				OR TRIM(s.repository_path) != ''` + recordedFilter + `
			  )
			ORDER BY s.session_id`
		for _, m := range localMachines {
			args = append(args, m)
		}
		for _, m := range localMachines {
			args = append(args, m)
		}
	} else {
		query = `
			SELECT s.session_id, ` + filePathExpr + `, s.project, s.root_path,
				s.git_remote, s.git_remote_name, ` + recordedExpr + `,
				s.repository_path, s.worktree_name, s.worktree_root_path,
				s.worktree_relationship, s.checkout_state, s.git_branch,
				s.remote_resolution, s.remote_candidate_count, s.observed_at
			FROM session_project_identity_snapshot_changes c
			JOIN session_project_identity_snapshots s
			  ON s.session_id = c.session_id AND s.project = c.project
			JOIN sessions owner ON owner.id = s.session_id` + deletedClause + `
			WHERE c.revision > ? AND c.revision <= ? AND c.deleted = 0
			  AND s.session_id NOT LIKE '%~%'
			  AND owner.machine IN (` + machinePlaceholders + `)
			  AND s.machine IN (` + machinePlaceholders + `)
			  AND (
				s.remote_resolution IN ('resolved', 'ambiguous')
				OR TRIM(s.git_remote) != ''
				OR TRIM(s.worktree_root_path) != ''
				OR TRIM(s.repository_path) != ''` + recordedFilter + `
			  )
			ORDER BY s.session_id`
		args = append(args, after.Revision, currentRev)
		for _, m := range localMachines {
			args = append(args, m)
		}
		for _, m := range localMachines {
			args = append(args, m)
		}
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("querying local origin metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var item RemoteOriginSessionIdentity
		if err := rows.Scan(
			&item.SessionID,
			&item.FilePath,
			&item.Project,
			&item.RootPath,
			&item.GitRemote,
			&item.GitRemoteName,
			&item.RecordedGitRemote,
			&item.RepositoryPath,
			&item.WorktreeName,
			&item.WorktreeRootPath,
			&item.WorktreeRelationship,
			&item.CheckoutState,
			&item.GitBranch,
			&item.RemoteResolution,
			&item.RemoteCandidateCount,
			&item.ObservedAt,
		); err != nil {
			return RemoteOriginMetadataSnapshot{}, fmt.Errorf("scanning local origin metadata: %w", err)
		}
		item.GitRemote = export.SanitizeGitRemoteForStorage(item.GitRemote)
		item.RecordedGitRemote = export.SanitizeGitRemoteForStorage(item.RecordedGitRemote)
		snap.Sessions = append(snap.Sessions, item)
	}
	if err := rows.Err(); err != nil {
		return RemoteOriginMetadataSnapshot{}, fmt.Errorf("iterating local origin metadata: %w", err)
	}
	return snap, nil
}

// LoadRemoteOriginMetadataCursor returns the persisted remote origin metadata
// cursor for host, or a zero cursor if none has been recorded yet.
func (db *DB) LoadRemoteOriginMetadataCursor(
	ctx context.Context,
	host string,
) (RemoteOriginMetadataCursor, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return RemoteOriginMetadataCursor{}, nil
	}
	raw, err := db.GetSyncState(ctx, remoteOriginMetadataCursorKey(host))
	if err != nil {
		return RemoteOriginMetadataCursor{}, fmt.Errorf("reading origin metadata cursor for %s: %w", host, err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return RemoteOriginMetadataCursor{}, nil
	}
	var cursor RemoteOriginMetadataCursor
	if err := json.Unmarshal([]byte(raw), &cursor); err != nil {
		//nolint:nilerr // Corrupt cursor falls back to a full metadata refresh.
		return RemoteOriginMetadataCursor{}, nil
	}
	cursor.DatabaseID = strings.TrimSpace(cursor.DatabaseID)
	if cursor.Revision < 0 {
		cursor.Revision = 0
	}
	return cursor, nil
}

// GetRemoteSessionOriginSnapshotProject returns the stored snapshot project
// label for a synced session when it already holds resolved or Git-backed
// origin identity. Remote transcript re-imports use this to preserve the
// source repository label instead of regressing to a worktree directory basename.
func (db *DB) GetRemoteSessionOriginSnapshotProject(
	ctx context.Context,
	sessionID string,
) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", false, nil
	}
	var project string
	err := db.getReader().QueryRowContext(ctx, `
		SELECT project
		FROM session_project_identity_snapshots
		WHERE session_id = ?
		  AND project != ''
		  AND (
			remote_resolution IN ('resolved', 'ambiguous')
			OR TRIM(git_remote) != ''
			OR TRIM(recorded_git_remote) != ''
			OR worktree_relationship IN ('main', 'linked')
		  )`, sessionID,
	).Scan(&project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading stored origin snapshot project for %s: %w", sessionID, err)
	}
	return project, true, nil
}

// RemoteSessionDirectory is a synced session's working directory on its
// originating machine, with what the archive already knows about it.
type RemoteSessionDirectory struct {
	SessionID         string // without the host prefix
	Cwd               string
	Project           string // before mappings and assignments
	GitBranch         string
	RecordedGitRemote string
}

// ListRemoteSessionsWithoutCheckout returns host's synced sessions that have a
// working directory but no verified checkout. A remote URL or repository path
// recorded in the transcript does not verify one: the folder can still be a
// linked worktree of a repository elsewhere.
func (db *DB) ListRemoteSessionsWithoutCheckout(
	ctx context.Context, host string,
) ([]RemoteSessionDirectory, error) {
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT substr(s.id, length(?1) + 2), s.cwd,
			COALESCE(NULLIF(snap.project, ''), s.project),
			COALESCE(NULLIF(TRIM(s.git_branch), ''), TRIM(snap.git_branch), ''),
			COALESCE(snap.recorded_git_remote, '')
		FROM sessions s
		LEFT JOIN session_project_identity_snapshots snap ON snap.session_id = s.id
		WHERE s.machine = ?1
		  AND substr(s.id, 1, length(?1) + 1) = ?1 || '~'
		  AND s.deleted_at IS NULL
		  AND TRIM(s.cwd) != ''
		  AND COALESCE(snap.worktree_relationship, '') IN ('', 'unknown')`, host)
	if err != nil {
		return nil, fmt.Errorf("listing sessions without a checkout for %s: %w", host, err)
	}
	defer func() { _ = rows.Close() }()
	var sessions []RemoteSessionDirectory
	for rows.Next() {
		var session RemoteSessionDirectory
		if err := rows.Scan(&session.SessionID, &session.Cwd, &session.Project,
			&session.GitBranch, &session.RecordedGitRemote); err != nil {
			return nil, fmt.Errorf("scanning session without a checkout for %s: %w", host, err)
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating sessions without a checkout for %s: %w", host, err)
	}
	return sessions, nil
}

// ApplyRemoteOriginMetadata applies remote originating-machine session identity
// snapshots to already-imported sessions for host and, when advanceCursor is
// true, persists the remote cursor in the same transaction.
func (db *DB) ApplyRemoteOriginMetadata(
	ctx context.Context,
	host string,
	snap RemoteOriginMetadataSnapshot,
	advanceCursor bool,
) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := db.requireWritable(); err != nil {
		return 0, err
	}
	host = strings.TrimSpace(host)
	if host == "" || !snap.Available {
		return 0, nil
	}
	updated := 0
	err := db.Update(ctx, func(tx *sql.Tx) error {
		if len(snap.Sessions) > 0 {
			scope := originSessionScope{
				machine: host, idPrefix: host + "~", matchFilePath: true,
			}
			mappings, err := db.loadActiveWorktreeMappings(ctx, tx, host)
			if err != nil {
				return err
			}
			for _, item := range snap.Sessions {
				changed, err := applyOriginSessionTx(ctx, tx, scope, mappings, item)
				if err != nil {
					return err
				}
				if changed {
					updated++
				}
			}
		}
		if advanceCursor && strings.TrimSpace(snap.DatabaseID) != "" {
			encoded, err := json.Marshal(RemoteOriginMetadataCursor{
				DatabaseID: strings.TrimSpace(snap.DatabaseID),
				Revision:   snap.Revision,
				TargetDirs: snap.TargetDirs,
			})
			if err != nil {
				return fmt.Errorf("encoding origin metadata cursor for %s: %w", host, err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO pg_sync_state (key, value)
				VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET
					value = excluded.value`,
				remoteOriginMetadataCursorKey(host), string(encoded),
			); err != nil {
				return fmt.Errorf("saving origin metadata cursor for %s: %w", host, err)
			}
		}
		return nil
	})
	return updated, err
}

// ApplySourceOriginIdentities applies identity snapshots that another
// machine's archive exported to the sessions a filesystem session source
// indexed under that machine's key. Filesystem sources keep native session
// IDs, so snapshots match by session ID within machine only.
func (db *DB) ApplySourceOriginIdentities(
	ctx context.Context,
	machine string,
	sessions []RemoteOriginSessionIdentity,
) (int, error) {
	if err := db.requireWritable(); err != nil {
		return 0, err
	}
	machine = strings.TrimSpace(machine)
	if machine == "" || len(sessions) == 0 {
		return 0, nil
	}
	scope := originSessionScope{machine: machine}
	updated := 0
	err := db.Update(ctx, func(tx *sql.Tx) error {
		mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
		if err != nil {
			return err
		}
		for _, item := range sessions {
			changed, err := applyOriginSessionTx(ctx, tx, scope, mappings, item)
			if err != nil {
				return err
			}
			if changed {
				updated++
			}
		}
		return nil
	})
	return updated, err
}

// originSessionScope names where an origin snapshot's session lives in this
// archive: the machine key it was indexed under, the prefix that archive adds
// to native session IDs, and whether the origin file path may identify it.
type originSessionScope struct {
	machine       string
	idPrefix      string
	matchFilePath bool
}

type matchedRemoteSession struct {
	id      string
	agent   string
	machine string
	project string
	cwd     string
}

type storedSnapshotRow struct {
	project              string
	machine              string
	rootPath             string
	gitRemote            string
	gitRemoteName        string
	recordedGitRemote    string
	repositoryPath       string
	worktreeName         string
	worktreeRootPath     string
	worktreeRelationship export.WorktreeRelationship
	checkoutState        export.CheckoutState
	gitBranch            string
	remoteResolution     export.ProjectResolution
	remoteCandidateCount int
	observedAt           string
	normalizedRemote     string
	keySource            string
	key                  string
}

func applyOriginSessionTx(
	ctx context.Context,
	tx *sql.Tx,
	scope originSessionScope,
	mappings []WorktreeProjectMapping,
	item RemoteOriginSessionIdentity,
) (bool, error) {
	item.SessionID = strings.TrimSpace(item.SessionID)
	item.GitRemote = export.SanitizeGitRemoteForStorage(item.GitRemote)
	item.RecordedGitRemote = export.SanitizeGitRemoteForStorage(item.RecordedGitRemote)
	if item.SessionID == "" || !item.HasIdentity() {
		return false, nil
	}

	target, found, err := findOriginSessionTx(ctx, tx, scope, item.SessionID, item.FilePath)
	if err != nil || !found {
		return false, err
	}

	var existing storedSnapshotRow
	hasExisting := true
	err = tx.QueryRowContext(ctx, `
		SELECT project, machine, root_path, git_remote, git_remote_name,
			recorded_git_remote, repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, target.id,
	).Scan(
		&existing.project, &existing.machine, &existing.rootPath,
		&existing.gitRemote, &existing.gitRemoteName,
		&existing.recordedGitRemote, &existing.repositoryPath,
		&existing.worktreeName, &existing.worktreeRootPath,
		&existing.worktreeRelationship, &existing.checkoutState,
		&existing.gitBranch, &existing.remoteResolution,
		&existing.remoteCandidateCount, &existing.observedAt,
		&existing.normalizedRemote, &existing.keySource, &existing.key,
	)
	if errors.Is(err, sql.ErrNoRows) {
		hasExisting = false
	} else if err != nil {
		return false, fmt.Errorf("reading existing origin snapshot for %s: %w", target.id, err)
	}

	snapshotProject := strings.TrimSpace(item.Project)
	if snapshotProject == "" {
		snapshotProject = strings.TrimSpace(target.project)
	}
	if snapshotProject == "" {
		return false, nil
	}

	rootPath := item.RootPath
	if rootPath == "" {
		rootPath = target.cwd
	}
	observedAt := parseOriginObservedAt(item.ObservedAt, existing.observedAt)

	obs := export.ProjectIdentityObservation{
		SessionID:            target.id,
		Project:              snapshotProject,
		Machine:              target.machine,
		RootPath:             rootPath,
		GitRemote:            item.GitRemote,
		GitRemoteName:        strings.TrimSpace(item.GitRemoteName),
		RepositoryPath:       item.RepositoryPath,
		WorktreeName:         strings.TrimSpace(item.WorktreeName),
		WorktreeRootPath:     item.WorktreeRootPath,
		WorktreeRelationship: item.WorktreeRelationship,
		CheckoutState:        item.CheckoutState,
		GitBranch:            strings.TrimSpace(item.GitBranch),
		RemoteResolution:     item.RemoteResolution,
		RemoteCandidateCount: item.RemoteCandidateCount,
		ObservedAt:           observedAt,
	}

	recordedRemote := item.RecordedGitRemote
	if recordedRemote == "" && hasExisting {
		recordedRemote = export.SanitizeGitRemoteForStorage(existing.recordedGitRemote)
	}
	if recordedRemote != "" && obs.GitRemote == "" {
		obs = export.WithRecordedGitRemote(obs, recordedRemote)
	}
	obs, err = normalizeProjectIdentityObservation(obs)
	if err != nil {
		return false, fmt.Errorf("normalizing origin snapshot for %s: %w", target.id, err)
	}
	observedAtStr := obs.ObservedAt.UTC().Format(time.RFC3339Nano)

	snapshotChanged := !hasExisting ||
		existing.project != obs.Project ||
		existing.machine != obs.Machine ||
		existing.rootPath != obs.RootPath ||
		existing.gitRemote != obs.GitRemote ||
		existing.gitRemoteName != obs.GitRemoteName ||
		existing.recordedGitRemote != recordedRemote ||
		existing.repositoryPath != obs.RepositoryPath ||
		existing.worktreeName != obs.WorktreeName ||
		existing.worktreeRootPath != obs.WorktreeRootPath ||
		existing.worktreeRelationship != obs.WorktreeRelationship ||
		existing.checkoutState != obs.CheckoutState ||
		existing.gitBranch != obs.GitBranch ||
		existing.remoteResolution != obs.RemoteResolution ||
		existing.remoteCandidateCount != obs.RemoteCandidateCount ||
		existing.observedAt != observedAtStr ||
		existing.normalizedRemote != obs.NormalizedRemote ||
		existing.keySource != obs.KeySource ||
		existing.key != obs.Key

	if snapshotChanged {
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
				key = excluded.key,
				-- A folder that the transcript proved also proves the checkout around
				-- it, but not another repository found there later.
				path_exact = CASE WHEN machine != excluded.machine
					OR NOT agentsview_stored_root_within(root_path, excluded.root_path)
					OR repository_path NOT IN ('', root_path, excluded.repository_path)
					THEN 0 ELSE path_exact END`,
			obs.SessionID, obs.Project, obs.Machine, obs.RootPath,
			obs.GitRemote, obs.GitRemoteName, recordedRemote, obs.RepositoryPath,
			obs.WorktreeName, obs.WorktreeRootPath, obs.WorktreeRelationship,
			obs.CheckoutState, obs.GitBranch, obs.RemoteResolution,
			obs.RemoteCandidateCount, observedAtStr,
			obs.NormalizedRemote, obs.KeySource, obs.Key,
		); err != nil {
			return false, fmt.Errorf("upserting origin snapshot for %s: %w", target.id, err)
		}
	}

	effectiveProject := target.project
	var hasAssignment bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM session_project_assignments WHERE session_id = ?)`,
		target.id,
	).Scan(&hasAssignment); err != nil {
		return false, fmt.Errorf("checking session project assignment for %s: %w", target.id, err)
	}
	if !hasAssignment {
		effectiveProject = snapshotProject
		mappingCwd := target.cwd
		if mappingCwd == "" {
			mappingCwd = obs.RootPath
		}
		if mappingCwd != "" && len(mappings) > 0 {
			if mapped, ok := ResolveWorktreeProjectFromSortedMappings(mappings, mappingCwd, snapshotProject); ok {
				effectiveProject = mapped
			}
		}
	}

	projectChanged := effectiveProject != "" && effectiveProject != target.project
	if projectChanged {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET project = ?,
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ?`, effectiveProject, target.id,
		); err != nil {
			return false, fmt.Errorf("updating session project for %s: %w", target.id, err)
		}
	}

	branchChanged := false
	if strings.TrimSpace(obs.GitBranch) != "" {
		var err error
		branchChanged, err = syncSessionGitBranchFromSnapshotTx(ctx, tx, target.id, target.agent)
		if err != nil {
			return false, err
		}
	}

	if !snapshotChanged && !projectChanged && !branchChanged {
		return false, nil
	}

	projects := []string{target.project, effectiveProject}
	if err := reconcileProjectIdentityAggregateKeyExec(
		ctx, tx, obs.Machine, obs.RootPath, obs.GitRemote, projects,
	); err != nil {
		return false, err
	}
	if hasExisting && (existing.machine != obs.Machine ||
		existing.rootPath != obs.RootPath ||
		existing.gitRemote != obs.GitRemote) {
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, existing.machine, existing.rootPath, existing.gitRemote,
			append(projects, existing.project),
		); err != nil {
			return false, err
		}
	}
	return true, nil
}

func findOriginSessionTx(
	ctx context.Context,
	tx *sql.Tx,
	scope originSessionScope,
	rawSessionID, remoteFilePath string,
) (matchedRemoteSession, bool, error) {
	host := scope.machine
	var target matchedRemoteSession
	err := tx.QueryRowContext(ctx, `
		SELECT id, agent, machine, project, cwd
		FROM sessions
		WHERE id = ? AND machine = ? AND deleted_at IS NULL`,
		scope.idPrefix+rawSessionID, host,
	).Scan(&target.id, &target.agent, &target.machine, &target.project, &target.cwd)
	if err == nil {
		return target, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return matchedRemoteSession{}, false, fmt.Errorf("looking up origin session %s: %w", rawSessionID, err)
	}

	remoteFilePath = strings.TrimSpace(remoteFilePath)
	if !scope.matchFilePath || remoteFilePath == "" {
		return matchedRemoteSession{}, false, nil
	}
	exactPath := host + ":" + remoteFilePath
	normalizedPath := host + ":" + strings.ReplaceAll(remoteFilePath, `\`, "/")
	rows, err := tx.QueryContext(ctx, `
		SELECT id, agent, machine, project, cwd
		FROM sessions
		WHERE machine = ?
		  AND (file_path = ? OR REPLACE(file_path, '\', '/') = ?)
		  AND deleted_at IS NULL
		LIMIT 2`,
		host, exactPath, normalizedPath,
	)
	if err != nil {
		return matchedRemoteSession{}, false, fmt.Errorf("looking up remote session by path: %w", err)
	}
	defer func() { _ = rows.Close() }()

	matches := make([]matchedRemoteSession, 0, 2)
	for rows.Next() {
		var row matchedRemoteSession
		if err := rows.Scan(&row.id, &row.agent, &row.machine, &row.project, &row.cwd); err != nil {
			return matchedRemoteSession{}, false, fmt.Errorf("scanning remote session by path: %w", err)
		}
		matches = append(matches, row)
	}
	if err := rows.Err(); err != nil {
		return matchedRemoteSession{}, false, fmt.Errorf("iterating remote session by path: %w", err)
	}
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	return matchedRemoteSession{}, false, nil
}

func parseOriginObservedAt(raw, fallback string) time.Time {
	for _, candidate := range []string{strings.TrimSpace(raw), strings.TrimSpace(fallback)} {
		if candidate == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, candidate); err == nil {
			return parsed.UTC()
		}
	}
	return time.Now().UTC()
}

func remoteOriginMetadataCursorKey(host string) string {
	return remoteOriginMetadataCursorPrefix + host
}

func loadLocalOriginMachineKeysTx(
	ctx context.Context,
	tx *sql.Tx,
	hasPGState bool,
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
	if hasPGState {
		if err := appendPGStateLocalMachinesTx(ctx, tx, set); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(set))
	for machine := range set {
		out = append(out, machine)
	}
	sort.Strings(out)
	return out, nil
}

func appendPGStateLocalMachinesTx(ctx context.Context, tx *sql.Tx, set map[string]struct{}) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT value FROM pg_sync_state
		WHERE key IN ('artifact_local_installation_id', 'artifact_local_machine_name')`)
	if err != nil {
		return fmt.Errorf("reading local machine identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return fmt.Errorf("scanning local machine identity: %w", err)
		}
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating local machine identities: %w", err)
	}
	return nil
}

func txHasTable(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`,
		table,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking table %s: %w", table, err)
	}
	return exists, nil
}

func txHasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("checking columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid        int
			name, kind string
			notNull    int
			def        sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &kind, &notNull, &def, &pk); err != nil {
			return false, fmt.Errorf("scanning columns of %s: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func readArchiveMetadataFallbackTx(ctx context.Context, tx *sql.Tx, keys ...string) (string, error) {
	for _, key := range keys {
		var value string
		err := tx.QueryRowContext(ctx,
			`SELECT value FROM archive_metadata WHERE key = ?`, key,
		).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading archive metadata %s: %w", key, err)
		}
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed, nil
		}
	}
	return "", nil
}

func readArchiveMetadataInt64Tx(ctx context.Context, tx *sql.Tx, key string) (int64, error) {
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, key,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading archive metadata %s: %w", key, err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("invalid archive metadata %s value %q", key, raw)
	}
	return parsed, nil
}
