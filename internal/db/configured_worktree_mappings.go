package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"go.kenn.io/agentsview/internal/worktree"
)

// configuredWorktreeMappings is an immutable, in-memory view. It is not
// stored in SQLite or exposed through rule CRUD or publication.
type configuredWorktreeMappings struct {
	machine string
	rules   []WorktreeProjectMapping
}

// WithConfiguredWorktreeMappings binds validated config rules to the local
// installation before a writable open can repair repository project names.
func WithConfiguredWorktreeMappings(machine string, rules []worktree.Rule) OpenOption {
	mappings := newConfiguredWorktreeMappings(machine, rules)
	return func(opts *openOptions) { opts.configuredWorktrees = mappings }
}

// SetConfiguredWorktreeMappings binds validated config rules to this
// installation, not to any remote machine ingested by the same archive.
func (db *DB) SetConfiguredWorktreeMappings(machine string, rules []worktree.Rule) {
	db.configuredWorktrees.Store(newConfiguredWorktreeMappings(machine, rules))
}

func newConfiguredWorktreeMappings(machine string, rules []worktree.Rule) *configuredWorktreeMappings {
	machine = strings.TrimSpace(machine)
	if len(rules) == 0 {
		return nil
	}
	mappings := make([]WorktreeProjectMapping, 0, len(rules))
	for _, rule := range rules {
		mappings = append(mappings, WorktreeProjectMapping{
			Machine: machine, PathPrefix: rule.PathPrefix,
			Layout: rule.Layout, Project: rule.Project, Enabled: true,
		})
	}
	return &configuredWorktreeMappings{machine: machine, rules: mappings}
}

// UseConfiguredWorktreeMappingsFrom gives a scratch rebuild the same in-memory
// rules as the original archive, without copying those rules from disk.
func (db *DB) UseConfiguredWorktreeMappingsFrom(source *DB) {
	db.configuredWorktrees.Store(source.configuredWorktrees.Load())
}

// Outside repository repair, a missing installation ID never identifies a
// machine. Only the repair resolver reads unbound rules and archive ownership
// together to recognize pre-adoption sessions.
func (db *DB) installedWorktreeMappings() *configuredWorktreeMappings {
	configured := db.configuredWorktrees.Load()
	if configured == nil || configured.machine == "" {
		return nil
	}
	return configured
}

// mergeConfiguredWorktreeMappings returns the effective rules in resolution
// order. An enabled archive rule owns its exact prefix; a disabled archive
// rule is still visible to callers listing stored metadata, but claims no cwd.
// An empty machine selects rules for all machines for inventory evaluation.
func (db *DB) mergeConfiguredWorktreeMappings(machine string, stored []WorktreeProjectMapping) []WorktreeProjectMapping {
	configured := db.installedWorktreeMappings()
	if configured == nil || (machine != "" && machine != configured.machine) {
		return stored
	}
	return configured.mergeForMachine(configured.machine, stored)
}

// Repair can run before installation adoption. Read ownership in the repair
// transaction rather than migrating machines during a preview or scoped apply.
func (configured *configuredWorktreeMappings) repairMappings(ctx context.Context, tx *sql.Tx, machine string, stored []WorktreeProjectMapping) ([]WorktreeProjectMapping, error) {
	if configured == nil {
		return stored, nil
	}
	if configured.machine == "" || machine != configured.machine {
		var installed, former, alias string
		err := tx.QueryRowContext(ctx, `SELECT
			COALESCE((SELECT value FROM pg_sync_state WHERE key = 'artifact_local_installation_id'), ''),
			COALESCE((SELECT value FROM pg_sync_state WHERE key = 'artifact_local_machine_name'), ''),
			COALESCE((SELECT value FROM pg_sync_state WHERE key = ?), '')`, MachineAliasKeyPrefix+machine).Scan(&installed, &former, &alias)
		if err != nil {
			return nil, err
		}
		switch {
		case configured.machine == "" && installed != "":
			return nil, errors.New("archive already has an installation owner; restore telemetry-install-id in the data directory before repairing projects with configured worktree mappings")
		case installed != "" && installed != configured.machine, alias != "" && alias != configured.machine:
			return stored, nil
		case machine == "", machine == "local":
			// Local ingestion sentinels.
		case installed == "" && machine == former:
			// Recorded owner awaiting adoption.
		case alias != "" && installed == configured.machine && alias == installed:
			// Already adopted name still present on a session.
		default:
			return stored, nil
		}
	}
	return configured.mergeForMachine(machine, stored), nil
}

func (configured *configuredWorktreeMappings) mergeForMachine(machine string, stored []WorktreeProjectMapping) []WorktreeProjectMapping {
	claimed := make(map[string]bool, len(stored))
	for _, mapping := range stored {
		if mapping.Enabled && mapping.Machine == machine {
			claimed[normalizedMappingPath(mapping.PathPrefix)] = true
		}
	}
	merged := make([]WorktreeProjectMapping, 0, len(stored)+len(configured.rules))
	merged = append(merged, stored...)
	for _, mapping := range configured.rules {
		if !claimed[mapping.PathPrefix] {
			mapping.Machine = machine
			merged = append(merged, mapping)
		}
	}
	sortWorktreeProjectMappings(merged)
	return merged
}
