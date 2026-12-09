package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const archiveMachineKeysSQL = `SELECT machine FROM sessions
	UNION SELECT machine FROM worktree_project_mappings
	UNION SELECT machine FROM project_identity_observations
	UNION SELECT machine FROM session_project_identity_snapshots
	UNION SELECT machine FROM project_identity_checkouts
	UNION SELECT machine FROM local_session_source_baselines`

type MachineIdentityCandidate struct {
	Machine       string
	Sessions      int
	WorktreeRules int
}

// ListMachineIdentityCandidates includes orphaned and trashed sessions and
// machines retained only in rules, so ownership can be selected before startup.
func (db *DB) ListMachineIdentityCandidates(ctx context.Context) ([]MachineIdentityCandidate, error) {
	rows, err := db.getReader().QueryContext(ctx, `SELECT machines.machine,
		(SELECT count(*) FROM sessions WHERE machine = machines.machine),
		(SELECT count(*) FROM worktree_project_mappings WHERE machine = machines.machine)
		FROM (`+archiveMachineKeysSQL+`) machines ORDER BY machines.machine`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []MachineIdentityCandidate
	for rows.Next() {
		var candidate MachineIdentityCandidate
		if err := rows.Scan(&candidate.Machine, &candidate.Sessions, &candidate.WorktreeRules); err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

// WithArchiveOwnership runs machine adoption after schema upgrades but before
// repository project repair evaluates the sessions' machine-scoped rules.
// It is only for writable opens of the local archive.
func WithArchiveOwnership(adopt func(context.Context, *DB) error) OpenOption {
	return func(opts *openOptions) { opts.adoptArchiveOwnership = adopt }
}

// EnsureInstallationIdentity adopts the archive's recorded local owner once.
// Archives that predate recorded ownership keep their named machines in place;
// the returned keys are left for an explicit AdoptMachineIdentity decision.
// The installation record is independent of this migration: replacing it starts
// a new installation and must not silently claim the previous one's sessions.
func (db *DB) EnsureInstallationIdentity(ctx context.Context, identity string) ([]string, error) {
	var unowned []string
	err := db.adoptMachineIdentity(ctx, identity, nil, false, &unowned)
	return unowned, err
}

// AdoptMachineIdentity records an operator's explicit ownership selection.
// Callers must hold the archive write-owner lock, with ingestion stopped.
func (db *DB) AdoptMachineIdentity(ctx context.Context, identity string, machines []string) error {
	return db.adoptMachineIdentity(ctx, identity, machines, true, nil)
}

func (db *DB) adoptMachineIdentity(
	ctx context.Context, identity string, machines []string, explicit bool, unowned *[]string,
) error {
	if strings.TrimSpace(identity) == "" || identity == "local" {
		return errors.New("installation identity is required")
	}
	return db.Update(ctx, func(tx *sql.Tx) error {
		if err := lockArtifactPublicationTx(ctx, tx); err != nil {
			return err
		}
		var installed, former string
		if err := tx.QueryRowContext(ctx, `SELECT
			COALESCE((SELECT value FROM pg_sync_state WHERE key = 'artifact_local_installation_id'), ''),
			COALESCE((SELECT value FROM pg_sync_state WHERE key = 'artifact_local_machine_name'), '')`).Scan(&installed, &former); err != nil {
			return fmt.Errorf("reading installation adoption state: %w", err)
		}
		if !explicit && installed != "" {
			return configureArtifactLocalMachineTx(ctx, tx, identity)
		}
		if !explicit && former == "" {
			keys, err := unownedMachineKeysTx(ctx, tx, identity)
			if err != nil {
				return err
			}
			*unowned = keys
		}
		if explicit {
			for _, machine := range machines {
				var known bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM (`+archiveMachineKeysSQL+`)
					WHERE machine = ?) OR EXISTS (SELECT 1 FROM pg_sync_state WHERE key = ?)`, machine, MachineAliasKeyPrefix+machine).Scan(&known); err != nil {
					return err
				}
				if strings.TrimSpace(machine) == "" || (!known && machine != former) {
					return fmt.Errorf("machine %q is not recorded in this archive", machine)
				}
			}
		}
		machines = slices.Clone(machines)
		if !explicit && former != "" {
			machines = append(machines, former)
		}
		// The local sentinel has always denoted this archive's own ingestion.
		machines = append(machines, "local", "")
		slices.Sort(machines)
		machines = slices.Compact(machines)
		// Validate the whole selection before flattening aliases. A previous ID
		// and its aliases can be explicitly adopted together in any order.
		for _, machine := range machines {
			var existing string
			err := tx.QueryRowContext(ctx, `SELECT value FROM pg_sync_state WHERE key = ?`, MachineAliasKeyPrefix+machine).Scan(&existing)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if existing != "" && existing != identity && !slices.Contains(machines, existing) {
				return fmt.Errorf("machine %q is already adopted by installation %q; include that installation ID to adopt its history too", machine, existing)
			}
		}
		for _, machine := range machines {
			if machine == identity {
				continue
			}
			if err := adoptMachineRowsTx(ctx, tx, machine, identity); err != nil {
				return err
			}
		}
		if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(ctx, tx, identity); err != nil {
			return err
		}
		// Ownership adoption runs before Open binds configured worktree rules,
		// so clear the applied rules digest to force the subsequent bind step
		// to reconcile inherited identities with those rules.
		if _, err := tx.ExecContext(ctx, deleteSyncStateQuery, configuredWorktreeMappingsDigestKey); err != nil {
			return err
		}
		// Old hostnames remain filter redirects, not future export authority.
		if _, err := tx.ExecContext(ctx, `DELETE FROM pg_sync_state WHERE key = 'artifact_local_machine_name'`); err != nil {
			return err
		}
		return configureArtifactLocalMachineTx(ctx, tx, identity)
	})
}

// unownedMachineKeysTx lists named machines that no recorded owner explains.
func unownedMachineKeysTx(ctx context.Context, tx *sql.Tx, identity string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT machine FROM (`+archiveMachineKeysSQL+`)
		WHERE machine NOT IN ('', 'local', ?) ORDER BY machine`, identity)
	if err != nil {
		return nil, fmt.Errorf("checking archive ownership: %w", err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func adoptMachineRowsTx(ctx context.Context, tx *sql.Tx, machine, identity string) error {
	var conflict string
	err := tx.QueryRowContext(ctx, `
		SELECT old.path_prefix FROM worktree_project_mappings old
		JOIN worktree_project_mappings target ON target.machine = ? AND target.path_prefix = old.path_prefix
		WHERE old.machine = ? AND (old.project != target.project OR old.layout != target.layout
			OR old.pattern != target.pattern OR old.enabled != target.enabled OR old.original_project != target.original_project)
		LIMIT 1`, identity, machine).Scan(&conflict)
	if err == nil {
		return fmt.Errorf("conflicting worktree rules for %q on %q and %q; reconcile these rules before adopting the machine", conflict, machine, identity)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM worktree_project_mappings
		WHERE machine = ? AND path_prefix IN (SELECT path_prefix FROM worktree_project_mappings WHERE machine = ?)`, machine, identity); err != nil {
		return err
	}
	// Aggregates retain directly observed evidence over inherited evidence,
	// and compare timestamps only between observations with the same
	// provenance. Observations are UTC RFC3339Nano; remove Z before sorting
	// so whole seconds sort before fractional timestamps without losing precision.
	for _, pair := range [][2]string{{machine, identity}, {identity, machine}} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM project_identity_observations AS old
			WHERE old.machine = ? AND EXISTS (
				SELECT 1 FROM project_identity_observations target
				WHERE target.machine = ? AND target.project = old.project
					AND target.root_path = old.root_path AND target.git_remote = old.git_remote
					AND (
						target.remote_inherited < old.remote_inherited
						OR (
							target.remote_inherited = old.remote_inherited
							AND rtrim(target.observed_at, 'Z') >= rtrim(old.observed_at, 'Z')
						)
					)
			)`, pair[0], pair[1]); err != nil {
			return err
		}
	}
	if err := adoptProjectIdentityCheckoutsTx(ctx, tx, machine, identity); err != nil {
		return err
	}
	for _, table := range []string{
		"worktree_project_mappings", "project_identity_observations",
		"session_project_identity_snapshots", "local_session_source_baselines",
	} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET machine = ? WHERE machine = ?", identity, machine); err != nil {
			return fmt.Errorf("adopting %s: %w", table, err)
		}
	}
	// Keep session IDs and content untouched. Advancing the normal write marker
	// makes both mirrors publish the changed machine, even for orphaned history.
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET machine = ?,
		local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE machine = ?`, identity, machine); err != nil {
		return fmt.Errorf("adopting sessions: %w", err)
	}
	if machine == "" || machine == "local" {
		return nil // A shared mirror cannot redirect every archive's local sentinel.
	}
	// Explicitly adopting a previous installation also moves its proven aliases;
	// keep redirects direct so readers never need chain or cycle resolution.
	if _, err := tx.ExecContext(ctx, `UPDATE pg_sync_state SET value = ?
		WHERE key LIKE 'machine\_alias:%' ESCAPE '\' AND value = ?`, identity, machine); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pg_sync_state(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, MachineAliasKeyPrefix+machine, identity)
	return err
}

func adoptProjectIdentityCheckoutsTx(ctx context.Context, tx *sql.Tx, machine, identity string) error {
	type checkoutRow struct {
		checkoutPath     string
		gitRemote        string
		normalizedRemote string
		remoteResolution string
		observedAtStr    string
		observedAt       time.Time
		hasTime          bool
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT checkout_path, git_remote, normalized_remote,
			remote_resolution, observed_at
		FROM project_identity_checkouts
		WHERE machine = ?`, machine)
	if err != nil {
		return fmt.Errorf("reading project identity checkouts to adopt: %w", err)
	}
	defer rows.Close()
	var oldRows []checkoutRow
	for rows.Next() {
		var r checkoutRow
		if err := rows.Scan(
			&r.checkoutPath, &r.gitRemote, &r.normalizedRemote,
			&r.remoteResolution, &r.observedAtStr,
		); err != nil {
			return fmt.Errorf("scanning project identity checkout to adopt: %w", err)
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, r.observedAtStr); parseErr == nil {
			r.observedAt = t
			r.hasTime = true
		}
		oldRows = append(oldRows, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating project identity checkouts to adopt: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing project identity checkouts to adopt: %w", err)
	}
	for _, r := range oldRows {
		var existingObsStr string
		err := tx.QueryRowContext(ctx, `
			SELECT observed_at
			FROM project_identity_checkouts
			WHERE machine = ? AND checkout_path = ?`,
			identity, r.checkoutPath,
		).Scan(&existingObsStr)
		if err == nil {
			existingTime, parseErr := time.Parse(time.RFC3339Nano, existingObsStr)
			if parseErr == nil && (!r.hasTime || !r.observedAt.After(existingTime)) {
				continue
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("checking target project identity checkout: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO project_identity_checkouts (
				machine, checkout_path, git_remote, normalized_remote,
				remote_resolution, observed_at
			) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(machine, checkout_path) DO UPDATE SET
				git_remote = excluded.git_remote,
				normalized_remote = excluded.normalized_remote,
				remote_resolution = excluded.remote_resolution,
				observed_at = excluded.observed_at`,
			identity, r.checkoutPath, r.gitRemote,
			r.normalizedRemote, r.remoteResolution, r.observedAtStr,
		); err != nil {
			return fmt.Errorf("merging adopted project identity checkout: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_identity_checkouts WHERE machine = ?`, machine,
	); err != nil {
		return fmt.Errorf("removing adopted project identity checkouts: %w", err)
	}
	return nil
}
