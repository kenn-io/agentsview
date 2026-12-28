package artifactdb

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ErrArtifactImportConflict reports two identities claiming the same durable
// artifact-import authority.
var ErrArtifactImportConflict = errors.New("artifact import conflict")

// ArtifactImportWork binds one pending checkpoint reference to its exact
// catalog identity.
type ArtifactImportWork struct {
	Origin            string
	Kind              string
	Name              string
	SHA256            string
	Size              int64
	AttemptGeneration int64
	QuarantinePending bool
	EnqueuedAt        string
}

// ArtifactPeerCheckpointHead is the highest exact checkpoint identity observed
// for one foreign origin.
type ArtifactPeerCheckpointHead struct {
	Origin           string
	Sequence         int
	CheckpointSHA256 string
	CheckpointSize   int64
}

// ArtifactCheckpointLanding records the exact foreign checkpoint whose full
// current-version session map has been durably satisfied.
type ArtifactCheckpointLanding struct {
	Origin           string
	Sequence         int
	CheckpointSHA256 string
	CheckpointSize   int64
}

// ArtifactImportedSession records the manifest last durably applied or
// intentionally suppressed for one foreign session.
type ArtifactImportedSession struct {
	Origin            string
	GID               string
	ManifestHash      string
	ImportedSessionID string
}

// EnqueueArtifactImport records exact checkpoint work without moving its FIFO
// position on replay. A higher checkpoint supersedes lower queued sequences.
func (store *Artifact) EnqueueArtifactImport(
	ctx context.Context, work ArtifactImportWork,
) error {
	if err := validateArtifactImportWork(work, false); err != nil {
		return err
	}
	sequence, err := ParseArtifactCheckpointSequence(work.Name)
	if err != nil {
		return err
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning artifact import enqueue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingSHA string
	var existingSize int64
	err = tx.QueryRowContext(ctx, `
		SELECT sha256, size
		FROM artifact_import_queue
		WHERE origin = ? AND kind = ? AND name = ?`,
		work.Origin, work.Kind, work.Name,
	).Scan(&existingSHA, &existingSize)
	switch {
	case err == nil && (existingSHA != work.SHA256 || existingSize != work.Size):
		return fmt.Errorf(
			"%w: checkpoint %s/%s has another identity",
			ErrArtifactImportConflict, work.Origin, work.Name,
		)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("reading artifact import identity: %w", err)
	}

	var highestName string
	err = tx.QueryRowContext(ctx, `
		SELECT name
		FROM artifact_import_queue
		WHERE origin = ? AND kind = 'checkpoints'
		ORDER BY name DESC
		LIMIT 1`, work.Origin,
	).Scan(&highestName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading highest artifact import checkpoint: %w", err)
	}
	if err == nil {
		highest, parseErr := ParseArtifactCheckpointSequence(highestName)
		if parseErr != nil {
			return fmt.Errorf("parsing queued artifact checkpoint: %w", parseErr)
		}
		if highest > sequence {
			return nil
		}
	}

	// The original schema requires three non-null version columns. Retry
	// every generation so sync can report files that still need an upgrade.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO artifact_import_queue (
			origin, kind, name, sha256, size,
			required_checkpoint_version,
			required_manifest_version,
			required_segment_version,
			attempt_generation
		) VALUES (?, ?, ?, ?, ?, 1, 1, 1, ?)
		ON CONFLICT(origin, kind, name) DO UPDATE SET
			attempt_generation = max(
				artifact_import_queue.attempt_generation,
				excluded.attempt_generation
			)`,
		work.Origin, work.Kind, work.Name, work.SHA256, work.Size,
		work.AttemptGeneration,
	)
	if err != nil {
		return fmt.Errorf("enqueueing artifact import: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM artifact_import_queue
		WHERE origin = ? AND kind = 'checkpoints' AND name < ?`,
		work.Origin, work.Name,
	)
	if err != nil {
		return fmt.Errorf("superseding older artifact imports: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing artifact import enqueue: %w", err)
	}
	return nil
}

// PendingArtifactImports returns one bounded FIFO page of work not yet attempted in the active generation.
func (store *Artifact) PendingArtifactImports(
	ctx context.Context,
	attemptGeneration int64,
	limit int,
) ([]ArtifactImportWork, error) {
	if attemptGeneration < 1 {
		return nil, errors.New("artifact import attempt generation must be positive")
	}
	if err := validateArtifactQueueLimit(limit); err != nil {
		return nil, err
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT
			origin, kind, name, sha256, size,
			attempt_generation, quarantine_pending, enqueued_at
		FROM artifact_import_queue
		WHERE attempt_generation < ?
		ORDER BY enqueued_at, origin, kind, name
		LIMIT ?`,
		attemptGeneration, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("reading artifact import queue: %w", err)
	}
	defer rows.Close()
	work := make([]ArtifactImportWork, 0, min(limit, 64))
	for rows.Next() {
		var item ArtifactImportWork
		if err := rows.Scan(
			&item.Origin, &item.Kind, &item.Name, &item.SHA256, &item.Size,
			&item.AttemptGeneration, &item.QuarantinePending, &item.EnqueuedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning artifact import queue: %w", err)
		}
		work = append(work, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating artifact import queue: %w", err)
	}
	return work, nil
}

// MarkArtifactImportQuarantinePending durably records intent to remove one
// exact invalid checkpoint before the artifact-store mutation occurs.
func (store *Artifact) MarkArtifactImportQuarantinePending(
	ctx context.Context,
	work ArtifactImportWork,
) (bool, error) {
	if err := validateArtifactImportWork(work, true); err != nil {
		return false, err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	result, err := store.Writer().ExecContext(ctx, `
		UPDATE artifact_import_queue
		SET quarantine_pending = 1
		WHERE origin = ? AND kind = ? AND name = ?
		  AND sha256 = ? AND size = ?
		  AND enqueued_at = ?`,
		work.Origin, work.Kind, work.Name,
		work.SHA256, work.Size, work.EnqueuedAt,
	)
	if err != nil {
		return false, fmt.Errorf("marking artifact import quarantine pending: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reading artifact import quarantine result: %w", err)
	}
	return affected == 1, nil
}

// ReserveArtifactImportAttemptGeneration returns a durable generation greater
// than every previously reserved retry pass.
func (store *Artifact) ReserveArtifactImportAttemptGeneration(
	ctx context.Context,
) (int64, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("beginning artifact import generation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var generation int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO artifact_import_attempt_generations(singleton, generation)
		VALUES (1, 1)
		ON CONFLICT(singleton) DO UPDATE SET
			generation = artifact_import_attempt_generations.generation + 1
		RETURNING generation`).Scan(&generation)
	if err != nil {
		return 0, fmt.Errorf("reserving artifact import generation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing artifact import generation: %w", err)
	}
	return generation, nil
}

// MarkArtifactImportAttempted moves only the exact claim into the supplied
// generation. A stale claim leaves newer work untouched.
func (store *Artifact) MarkArtifactImportAttempted(
	ctx context.Context,
	work ArtifactImportWork,
	attemptGeneration int64,
) (bool, error) {
	if err := validateArtifactImportWork(work, true); err != nil {
		return false, err
	}
	if attemptGeneration <= work.AttemptGeneration {
		return false, errors.New("artifact import attempt generation must advance")
	}
	result, err := store.Writer().ExecContext(ctx, `
		UPDATE artifact_import_queue
		SET attempt_generation = ?
		WHERE origin = ? AND kind = ? AND name = ?
		  AND sha256 = ? AND size = ?
		  AND attempt_generation = ? AND enqueued_at = ?`,
		attemptGeneration,
		work.Origin, work.Kind, work.Name, work.SHA256, work.Size,
		work.AttemptGeneration, work.EnqueuedAt,
	)
	if err != nil {
		return false, fmt.Errorf("marking artifact import attempted: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reading artifact import attempt result: %w", err)
	}
	return affected == 1, nil
}

// AcknowledgeArtifactImport removes only the exact durable claim.
func (store *Artifact) AcknowledgeArtifactImport(
	ctx context.Context, work ArtifactImportWork,
) (bool, error) {
	if err := validateArtifactImportWork(work, true); err != nil {
		return false, err
	}
	result, err := store.Writer().ExecContext(ctx, `
		DELETE FROM artifact_import_queue
		WHERE origin = ? AND kind = ? AND name = ?
		  AND sha256 = ? AND size = ?
		  AND attempt_generation = ? AND enqueued_at = ?`,
		work.Origin, work.Kind, work.Name, work.SHA256, work.Size,
		work.AttemptGeneration, work.EnqueuedAt,
	)
	if err != nil {
		return false, fmt.Errorf("acknowledging artifact import: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reading artifact import acknowledgement: %w", err)
	}
	return affected == 1, nil
}

// AcknowledgeArtifactImportAndDiscardStage atomically removes one exact
// terminally quarantined claim and any partial decode state bound to it.
func (store *Artifact) AcknowledgeArtifactImportAndDiscardStage(
	ctx context.Context, work ArtifactImportWork,
) (bool, error) {
	if err := validateArtifactImportWork(work, true); err != nil {
		return false, err
	}
	if !work.QuarantinePending {
		return false, errors.New("artifact import quarantine intent is required")
	}
	sequence, err := ParseArtifactCheckpointSequence(work.Name)
	if err != nil {
		return false, err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf(
			"beginning artifact import quarantine cleanup: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	var claimExists int
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM artifact_import_queue
			WHERE origin = ? AND kind = ? AND name = ?
			  AND sha256 = ? AND size = ?
			  AND attempt_generation = ? AND quarantine_pending = 1
			  AND enqueued_at = ?
		)`,
		work.Origin, work.Kind, work.Name, work.SHA256, work.Size,
		work.AttemptGeneration, work.EnqueuedAt,
	).Scan(&claimExists); err != nil {
		return false, fmt.Errorf(
			"validating artifact import quarantine claim: %w", err,
		)
	}
	if claimExists == 0 {
		return false, nil
	}

	var stageSHA string
	var stageSize int64
	err = tx.QueryRowContext(ctx, `
		SELECT checkpoint_sha256, checkpoint_size
		FROM artifact_checkpoint_stages
		WHERE origin = ? AND sequence = ?`,
		work.Origin, sequence,
	).Scan(&stageSHA, &stageSize)
	switch {
	case err == nil && (stageSHA != work.SHA256 || stageSize != work.Size):
		return false, fmt.Errorf(
			"%w: quarantined artifact checkpoint stage identity changed",
			ErrArtifactImportConflict,
		)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, fmt.Errorf(
			"reading quarantined artifact checkpoint stage: %w", err,
		)
	case err == nil:
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM artifact_checkpoint_stages
			WHERE origin = ? AND sequence = ?
			  AND checkpoint_sha256 = ? AND checkpoint_size = ?`,
			work.Origin, sequence, work.SHA256, work.Size,
		); err != nil {
			return false, fmt.Errorf(
				"discarding quarantined artifact checkpoint stage: %w", err,
			)
		}
	}

	result, err := tx.ExecContext(ctx, `
		DELETE FROM artifact_import_queue
		WHERE origin = ? AND kind = ? AND name = ?
		  AND sha256 = ? AND size = ?
		  AND attempt_generation = ? AND quarantine_pending = 1
		  AND enqueued_at = ?`,
		work.Origin, work.Kind, work.Name, work.SHA256, work.Size,
		work.AttemptGeneration, work.EnqueuedAt,
	)
	if err != nil {
		return false, fmt.Errorf(
			"acknowledging quarantined artifact import: %w", err,
		)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf(
			"reading quarantined artifact import acknowledgement: %w", err,
		)
	}
	if affected != 1 {
		return false, fmt.Errorf(
			"%w: quarantined artifact import claim changed",
			ErrArtifactImportConflict,
		)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf(
			"committing artifact import quarantine cleanup: %w", err,
		)
	}
	return true, nil
}

// ArtifactImportQueueStats reports all retained work.
func (store *Artifact) ArtifactImportQueueStats(
	ctx context.Context,
) (int, string, error) {
	var count int
	var oldest sql.NullString
	err := store.Reader().QueryRowContext(ctx, `
		SELECT count(*), min(enqueued_at) FROM artifact_import_queue`,
	).Scan(&count, &oldest)
	if err != nil {
		return 0, "", fmt.Errorf("reading artifact import queue stats: %w", err)
	}
	return count, oldest.String, nil
}

// RecordArtifactPeerCheckpointHead advances one origin monotonically and fails
// closed when the same sequence is claimed by another identity.
func (store *Artifact) RecordArtifactPeerCheckpointHead(
	ctx context.Context, head ArtifactPeerCheckpointHead,
) (bool, error) {
	if err := validateArtifactPeerCheckpointHead(head); err != nil {
		return false, err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("beginning artifact peer head update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existing ArtifactPeerCheckpointHead
	err = tx.QueryRowContext(ctx, `
		SELECT origin, sequence, checkpoint_sha256, checkpoint_size
		FROM artifact_peer_checkpoint_heads WHERE origin = ?`, head.Origin,
	).Scan(
		&existing.Origin, &existing.Sequence,
		&existing.CheckpointSHA256, &existing.CheckpointSize,
	)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO artifact_peer_checkpoint_heads (
				origin, sequence, checkpoint_sha256, checkpoint_size
			) VALUES (?, ?, ?, ?)`,
			head.Origin, head.Sequence, head.CheckpointSHA256, head.CheckpointSize,
		)
		if err != nil {
			return false, fmt.Errorf("inserting artifact peer head: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("committing artifact peer head: %w", err)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading artifact peer head: %w", err)
	}
	if head.Sequence < existing.Sequence {
		return false, nil
	}
	if head.Sequence == existing.Sequence {
		if head.CheckpointSHA256 != existing.CheckpointSHA256 ||
			head.CheckpointSize != existing.CheckpointSize {
			return false, fmt.Errorf(
				"%w: checkpoint %s sequence %d has another identity",
				ErrArtifactImportConflict, head.Origin, head.Sequence,
			)
		}
		return false, nil
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE artifact_peer_checkpoint_heads
		SET sequence = ?, checkpoint_sha256 = ?, checkpoint_size = ?
		WHERE origin = ?`,
		head.Sequence, head.CheckpointSHA256, head.CheckpointSize, head.Origin,
	)
	if err != nil {
		return false, fmt.Errorf("advancing artifact peer head: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing artifact peer head: %w", err)
	}
	return true, nil
}

// GetArtifactPeerCheckpointHead returns the retained highest identity.
func (store *Artifact) GetArtifactPeerCheckpointHead(
	ctx context.Context, origin string,
) (ArtifactPeerCheckpointHead, bool, error) {
	if strings.TrimSpace(origin) == "" || origin != strings.TrimSpace(origin) {
		return ArtifactPeerCheckpointHead{}, false,
			errors.New("artifact peer origin is required")
	}
	var head ArtifactPeerCheckpointHead
	err := store.Reader().QueryRowContext(ctx, `
		SELECT origin, sequence, checkpoint_sha256, checkpoint_size
		FROM artifact_peer_checkpoint_heads WHERE origin = ?`, origin,
	).Scan(
		&head.Origin, &head.Sequence,
		&head.CheckpointSHA256, &head.CheckpointSize,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactPeerCheckpointHead{}, false, nil
	}
	if err != nil {
		return ArtifactPeerCheckpointHead{}, false,
			fmt.Errorf("reading artifact peer head: %w", err)
	}
	return head, true, nil
}

// GetArtifactCheckpointLanding returns an identity and a fresh copy of its
// complete landed session map.
func (store *Artifact) GetArtifactCheckpointLanding(
	ctx context.Context, origin string,
) (ArtifactCheckpointLanding, map[string]string, bool, error) {
	return store.getArtifactCheckpointLanding(ctx, origin, nil)
}

// GetArtifactCheckpointLandingIdentity returns only the landed checkpoint
// identity without reading its potentially large session map.
func (store *Artifact) GetArtifactCheckpointLandingIdentity(
	ctx context.Context, origin string,
) (ArtifactCheckpointLanding, bool, error) {
	if strings.TrimSpace(origin) == "" || origin != strings.TrimSpace(origin) {
		return ArtifactCheckpointLanding{}, false,
			errors.New("artifact checkpoint landing origin is required")
	}
	var landing ArtifactCheckpointLanding
	err := store.Reader().QueryRowContext(ctx, `
		SELECT origin, sequence, checkpoint_sha256, checkpoint_size
		FROM artifact_checkpoint_landings WHERE origin = ?`, origin,
	).Scan(
		&landing.Origin, &landing.Sequence,
		&landing.CheckpointSHA256, &landing.CheckpointSize,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactCheckpointLanding{}, false, nil
	}
	if err != nil {
		return ArtifactCheckpointLanding{}, false,
			fmt.Errorf("reading artifact checkpoint landing identity: %w", err)
	}
	return landing, true, nil
}

func (store *Artifact) getArtifactCheckpointLanding(
	ctx context.Context,
	origin string,
	afterIdentity func(),
) (ArtifactCheckpointLanding, map[string]string, bool, error) {
	if strings.TrimSpace(origin) == "" || origin != strings.TrimSpace(origin) {
		return ArtifactCheckpointLanding{}, nil, false,
			errors.New("artifact checkpoint landing origin is required")
	}
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ArtifactCheckpointLanding{}, nil, false,
			fmt.Errorf("beginning artifact checkpoint landing read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var landing ArtifactCheckpointLanding
	err = tx.QueryRowContext(ctx, `
		SELECT origin, sequence, checkpoint_sha256, checkpoint_size
		FROM artifact_checkpoint_landings WHERE origin = ?`, origin,
	).Scan(
		&landing.Origin, &landing.Sequence,
		&landing.CheckpointSHA256, &landing.CheckpointSize,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ArtifactCheckpointLanding{}, nil, false, nil
	}
	if err != nil {
		return ArtifactCheckpointLanding{}, nil, false,
			fmt.Errorf("reading artifact checkpoint landing: %w", err)
	}
	if afterIdentity != nil {
		afterIdentity()
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT sessions.gid, sessions.manifest_hash
		FROM artifact_checkpoint_stage_sessions sessions
		JOIN artifact_checkpoint_stages stage
		  ON stage.origin = sessions.origin AND stage.sequence = sessions.sequence
		WHERE stage.origin = ? AND stage.sequence = ?
		  AND stage.checkpoint_sha256 = ? AND stage.checkpoint_size = ?
		  AND stage.complete = 1
		ORDER BY sessions.gid`,
		landing.Origin, landing.Sequence,
		landing.CheckpointSHA256, landing.CheckpointSize,
	)
	if err != nil {
		return ArtifactCheckpointLanding{}, nil, false,
			fmt.Errorf("reading artifact checkpoint landing map: %w", err)
	}
	defer rows.Close()
	sessionMap := make(map[string]string)
	for rows.Next() {
		var gid, manifestHash string
		if err := rows.Scan(&gid, &manifestHash); err != nil {
			return ArtifactCheckpointLanding{}, nil, false,
				fmt.Errorf("scanning artifact checkpoint landing map: %w", err)
		}
		sessionMap[gid] = manifestHash
	}
	if err := rows.Err(); err != nil {
		return ArtifactCheckpointLanding{}, nil, false,
			fmt.Errorf("iterating artifact checkpoint landing map: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ArtifactCheckpointLanding{}, nil, false,
			fmt.Errorf("committing artifact checkpoint landing read: %w", err)
	}
	return landing, sessionMap, true, nil
}

// ArtifactImportedManifestHashes returns provenance for a bounded exact GID
// set without scanning an origin's complete imported history.
func (store *Artifact) ArtifactImportedManifestHashes(
	ctx context.Context, origin string, gids []string,
) (map[string]string, error) {
	if strings.TrimSpace(origin) == "" || origin != strings.TrimSpace(origin) {
		return nil, errors.New("artifact imported-session origin is required")
	}
	if len(gids) > maxArtifactQueuePageSize {
		return nil, fmt.Errorf(
			"artifact imported-session query exceeds %d rows",
			maxArtifactQueuePageSize,
		)
	}
	unique := make([]string, 0, len(gids))
	seen := make(map[string]struct{}, len(gids))
	for _, gid := range gids {
		if !strings.HasPrefix(gid, origin+"~") || len(gid) == len(origin)+1 {
			return nil, fmt.Errorf("artifact imported-session GID %q has wrong origin", gid)
		}
		if _, ok := seen[gid]; ok {
			continue
		}
		seen[gid] = struct{}{}
		unique = append(unique, gid)
	}
	result := make(map[string]string, len(unique))
	if len(unique) == 0 {
		return result, nil
	}
	const gidChunkSize = db.MaxSQLVars - 1 // origin occupies one bind variable.
	for start := 0; start < len(unique); start += gidChunkSize {
		if err := func() error {
			chunk := unique[start:min(start+gidChunkSize, len(unique))]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, 0, len(chunk)+1)
			args = append(args, origin)
			for _, gid := range chunk {
				args = append(args, gid)
			}
			rows, err := store.Reader().QueryContext(ctx, `
			SELECT gid, manifest_hash
			FROM artifact_imported_sessions
			WHERE origin = ? AND gid IN (`+placeholders+`)`, args...)
			if err != nil {
				return fmt.Errorf(
					"reading artifact imported-session provenance: %w", err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var gid, manifestHash string
				if err := rows.Scan(&gid, &manifestHash); err != nil {
					_ = rows.Close()
					return fmt.Errorf(
						"scanning artifact imported-session provenance: %w", err,
					)
				}
				result[gid] = manifestHash
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf(
					"iterating artifact imported-session provenance: %w", err,
				)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf(
					"closing artifact imported-session provenance: %w", err,
				)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// RecordArtifactImportedSession advances durable per-session provenance.
func (store *Artifact) RecordArtifactImportedSession(
	ctx context.Context, imported ArtifactImportedSession,
) error {
	if err := validateArtifactImportedSession(imported); err != nil {
		return err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning artifact imported-session provenance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := recordArtifactImportedSessionTx(ctx, tx, imported); err != nil {
		return err
	}
	if err := satisfyAllArtifactCheckpointStagesTx(ctx, tx, imported); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing artifact imported-session provenance: %w", err)
	}
	return nil
}

func recordArtifactImportedSessionTx(
	ctx context.Context,
	tx *sql.Tx,
	imported ArtifactImportedSession,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO artifact_imported_sessions (
			origin, gid, manifest_hash, imported_session_id
		) VALUES (?, ?, ?, ?)
		ON CONFLICT(origin, gid) DO UPDATE SET
			manifest_hash = excluded.manifest_hash,
			imported_session_id = excluded.imported_session_id,
			imported_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE artifact_imported_sessions.manifest_hash <> excluded.manifest_hash
		   OR artifact_imported_sessions.imported_session_id <>
		      excluded.imported_session_id`,
		imported.Origin, imported.GID,
		imported.ManifestHash, imported.ImportedSessionID,
	)
	if err != nil {
		return fmt.Errorf("recording artifact imported-session provenance: %w", err)
	}
	return nil
}

func validateArtifactImportWork(
	work ArtifactImportWork, requireClaim bool,
) error {
	if strings.TrimSpace(work.Origin) == "" ||
		work.Origin != strings.TrimSpace(work.Origin) {
		return errors.New("artifact import origin is required")
	}
	if work.Kind != "checkpoints" {
		return errors.New("artifact import kind must be checkpoints")
	}
	if _, err := ParseArtifactCheckpointSequence(work.Name); err != nil {
		return err
	}
	if len(work.SHA256) != 64 || work.Size < 0 {
		return errors.New("complete artifact import identity is required")
	}
	if err := validateLowerHex(work.SHA256); err != nil {
		return err
	}
	if work.AttemptGeneration < 0 {
		return errors.New("artifact import attempt generation must not be negative")
	}
	if requireClaim && strings.TrimSpace(work.EnqueuedAt) == "" {
		return errors.New("artifact import enqueue time is required")
	}
	return nil
}

func validateArtifactPeerCheckpointHead(head ArtifactPeerCheckpointHead) error {
	if strings.TrimSpace(head.Origin) == "" ||
		head.Origin != strings.TrimSpace(head.Origin) {
		return errors.New("artifact peer origin is required")
	}
	if head.Sequence < 1 {
		return errors.New("artifact peer checkpoint sequence must be positive")
	}
	if len(head.CheckpointSHA256) != 64 || head.CheckpointSize < 0 {
		return errors.New("complete artifact peer checkpoint identity is required")
	}
	return validateLowerHex(head.CheckpointSHA256)
}

func validateArtifactCheckpointLanding(
	landing ArtifactCheckpointLanding,
) error {
	return validateArtifactPeerCheckpointHead(ArtifactPeerCheckpointHead(landing))
}

func validateArtifactImportedSession(imported ArtifactImportedSession) error {
	if strings.TrimSpace(imported.Origin) == "" ||
		imported.Origin != strings.TrimSpace(imported.Origin) {
		return errors.New("artifact imported-session origin is required")
	}
	if !strings.HasPrefix(imported.GID, imported.Origin+"~") ||
		len(imported.GID) == len(imported.Origin)+1 {
		return errors.New("artifact imported-session GID has wrong origin")
	}
	if len(imported.ManifestHash) != 64 {
		return errors.New("artifact imported-session manifest identity is incomplete")
	}
	if err := validateLowerHex(imported.ManifestHash); err != nil {
		return err
	}
	if strings.TrimSpace(imported.ImportedSessionID) == "" {
		return errors.New("artifact imported session ID is required")
	}
	return nil
}

func validateLowerHex(value string) error {
	if value != strings.ToLower(value) {
		return errors.New("artifact identity must be lowercase hexadecimal")
	}
	if _, err := hex.DecodeString(value); err != nil {
		return fmt.Errorf("artifact identity must be hexadecimal: %w", err)
	}
	return nil
}

// ParseArtifactCheckpointSequence validates the canonical checkpoint filename
// and the sequence range shared by artifact ingestion and durable import state.
func ParseArtifactCheckpointSequence(name string) (int, error) {
	if len(name) != len("cp-0000000001.json") ||
		!strings.HasPrefix(name, "cp-") ||
		!strings.HasSuffix(name, ".json") {
		return 0, errors.New("artifact import checkpoint name is invalid")
	}
	sequence64, err := strconv.ParseInt(name[3:13], 10, 32)
	if err != nil || sequence64 < 1 ||
		fmt.Sprintf("cp-%010d.json", sequence64) != name {
		return 0, errors.New("artifact import checkpoint name is invalid")
	}
	return int(sequence64), nil
}
