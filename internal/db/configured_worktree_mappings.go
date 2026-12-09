package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/worktree"
)

const configuredWorktreeMappingsDigestKey = "configured_worktree_mappings_digest"

// configuredWorktreeMappings is an immutable, in-memory view. It is not
// stored in SQLite or exposed through rule CRUD or publication.
type configuredWorktreeMappings struct {
	machine string
	rules   []WorktreeProjectMapping
}

// WithConfiguredWorktreeMappings gives a writable open the validated config
// rules. The open binds them once it has adopted archive ownership, before it
// repairs repository project names. If the archive records no local
// installation, the rules stay unbound and the open leaves that repair pending.
func WithConfiguredWorktreeMappings(rules []worktree.Rule) OpenOption {
	return func(opts *openOptions) { opts.configuredWorktreeRules = rules }
}

// BindConfiguredWorktreeMappings binds config rules to the machine key the
// archive records for its local installation, which is the key local sessions
// carry. Config rules never apply to remote machines in the same archive.
func (db *DB) BindConfiguredWorktreeMappings(ctx context.Context, rules []worktree.Rule) error {
	if len(rules) == 0 {
		db.SetConfiguredWorktreeMappings("", nil)
		if db.readOnly {
			return nil
		}
		machine, err := db.GetSyncState(ctx, artifactLocalInstallationStateKey)
		if err != nil {
			return fmt.Errorf("reading local installation for worktree mappings: %w", err)
		}
		return db.reconcileConfiguredWorktreeMappingsChange(ctx, machine)
	}
	machine, err := db.GetSyncState(ctx, artifactLocalInstallationStateKey)
	if err != nil {
		return fmt.Errorf("reading local installation for worktree mappings: %w", err)
	}
	db.SetConfiguredWorktreeMappings(machine, rules)
	if db.readOnly {
		return nil
	}
	return db.reconcileConfiguredWorktreeMappingsChange(ctx, machine)
}

func (db *DB) reconcileConfiguredWorktreeMappingsChange(ctx context.Context, machine string) error {
	machine = strings.TrimSpace(machine)
	if machine == "" {
		return nil
	}
	nextDigest := configuredWorktreeMappingsDigest(machine, db.installedWorktreeMappings())
	prevDigest, err := db.GetSyncState(ctx, configuredWorktreeMappingsDigestKey)
	if err != nil {
		return fmt.Errorf("reading configured worktree mappings digest: %w", err)
	}
	if prevDigest == nextDigest {
		return nil
	}
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		if err := db.reconcileInheritedWorktreeIdentitiesForMachineTx(ctx, tx, machine); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO pg_sync_state (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			configuredWorktreeMappingsDigestKey, nextDigest,
		)
		return err
	}); err != nil {
		return fmt.Errorf("reconciling inherited worktree identities for configured worktree mappings: %w", err)
	}
	return nil
}

func configuredWorktreeMappingsDigest(machine string, configured *configuredWorktreeMappings) string {
	if configured == nil || len(configured.rules) == 0 {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(machine))
	_, _ = h.Write([]byte{'\x00'})
	for _, r := range configured.rules {
		_, _ = h.Write([]byte(r.PathPrefix))
		_, _ = h.Write([]byte{'\x00'})
		_, _ = h.Write([]byte(r.Layout))
		_, _ = h.Write([]byte{'\x00'})
		_, _ = h.Write([]byte(r.Project))
		_, _ = h.Write([]byte{'\x00'})
		_, _ = h.Write([]byte(r.Pattern))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SetConfiguredWorktreeMappings binds validated config rules to machine. An
// empty machine leaves them unbound.
func (db *DB) SetConfiguredWorktreeMappings(machine string, rules []worktree.Rule) {
	db.configuredWorktrees.Store(newConfiguredWorktreeMappings(machine, rules))
}

// ConfiguredWorktreeMappingsBound reports whether config rules are bound to a
// machine and therefore apply to its sessions.
func (db *DB) ConfiguredWorktreeMappingsBound() bool {
	return db.configuredWorktrees.Load() != nil
}

func newConfiguredWorktreeMappings(machine string, rules []worktree.Rule) *configuredWorktreeMappings {
	machine = strings.TrimSpace(machine)
	if machine == "" || len(rules) == 0 {
		return nil
	}
	mappings := make([]WorktreeProjectMapping, 0, len(rules))
	for _, rule := range rules {
		mappings = append(mappings, WorktreeProjectMapping{
			Machine: machine, PathPrefix: rule.PathPrefix,
			Layout: rule.Layout, Project: rule.Project, Pattern: rule.Pattern,
			Enabled: true,
		})
	}
	return &configuredWorktreeMappings{machine: machine, rules: mappings}
}

// UseConfiguredWorktreeMappingsFrom gives a scratch rebuild the same in-memory
// rules as the original archive, without copying those rules from disk.
func (db *DB) UseConfiguredWorktreeMappingsFrom(source *DB) {
	db.configuredWorktrees.Store(source.configuredWorktrees.Load())
}

// installedWorktreeMappings returns the config rules bound to this
// installation's machine key, or nil when there are none.
func (db *DB) installedWorktreeMappings() *configuredWorktreeMappings {
	return db.configuredWorktrees.Load()
}

// configuredMappingsForMachine returns the config rules that apply to machine,
// for display beside the archive's stored rules.
func (db *DB) configuredMappingsForMachine(machine string) []WorktreeProjectMapping {
	configured := db.installedWorktreeMappings()
	if configured == nil || machine != configured.machine {
		return nil
	}
	return slices.Clone(configured.rules)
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
