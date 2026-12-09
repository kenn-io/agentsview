package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/worktree"
)

const configuredWorktreeMappingsSnapshotKey = "configured_worktree_mappings_snapshot"

type persistedConfiguredWorktreeMappings struct {
	Machine string          `json:"machine"`
	Rules   []worktree.Rule `json:"rules,omitempty"`
}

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
// carry. Config rules never apply to remote machines in the same archive. On a
// writable archive, persisted rule changes also republish affected sessions to
// conversation_session_changes so incremental consumers stay aligned across
// daemon restarts, including when the last configured rule is removed.
func (db *DB) BindConfiguredWorktreeMappings(ctx context.Context, rules []worktree.Rule) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var machine string
	if len(rules) > 0 {
		var err error
		machine, err = db.GetSyncState(ctx, artifactLocalInstallationStateKey)
		if err != nil {
			return fmt.Errorf("reading local installation for worktree mappings: %w", err)
		}
		machine = strings.TrimSpace(machine)
	}
	if db.readOnly {
		db.SetConfiguredWorktreeMappings(machine, rules)
		return nil
	}
	nextState := persistedConfiguredWorktreeMappings{}
	if machine != "" && len(rules) > 0 {
		nextState = persistedConfiguredWorktreeMappings{
			Machine: machine,
			Rules:   slices.Clone(rules),
		}
	}
	nextRaw, err := json.Marshal(nextState)
	if err != nil {
		return fmt.Errorf("encoding configured worktree mappings snapshot: %w", err)
	}
	nextSnapshot := string(nextRaw)

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning configured worktree mapping bind: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevSnapshot string
	hadPrev := true
	err = tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		configuredWorktreeMappingsSnapshotKey,
	).Scan(&prevSnapshot)
	if errors.Is(err, sql.ErrNoRows) {
		hadPrev = false
		prevSnapshot = ""
	} else if err != nil {
		return fmt.Errorf("reading configured worktree mappings snapshot: %w", err)
	}

	if hadPrev || len(nextState.Rules) > 0 {
		if prevSnapshot != nextSnapshot {
			var prevState persistedConfiguredWorktreeMappings
			if prevSnapshot != "" {
				_ = json.Unmarshal([]byte(prevSnapshot), &prevState)
			}
			prevConfigured := newConfiguredWorktreeMappings(prevState.Machine, prevState.Rules)
			nextConfigured := newConfiguredWorktreeMappings(nextState.Machine, nextState.Rules)
			machines := []string{}
			for _, m := range []string{prevState.Machine, nextState.Machine} {
				m = strings.TrimSpace(m)
				if m != "" && !slices.Contains(machines, m) {
					machines = append(machines, m)
				}
			}
			for _, m := range machines {
				stored, err := storedActiveWorktreeMappings(ctx, tx, m)
				if err != nil {
					return err
				}
				before := stored
				if prevConfigured != nil && prevConfigured.machine == m {
					before = prevConfigured.mergeForMachine(m, stored)
				}
				after := stored
				if nextConfigured != nil && nextConfigured.machine == m {
					after = nextConfigured.mergeForMachine(m, stored)
				}
				if err := republishMappedProjectSessionsBetweenTx(ctx, tx, m, before, after); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO archive_metadata (key, value)
				VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET
					value = excluded.value,
					updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
				configuredWorktreeMappingsSnapshotKey, nextSnapshot,
			); err != nil {
				return fmt.Errorf("saving configured worktree mappings snapshot: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing configured worktree mapping bind: %w", err)
	}
	db.SetConfiguredWorktreeMappings(machine, rules)
	return nil
}

// SetConfiguredWorktreeMappings binds validated config rules to machine. An
// empty machine leaves them unbound.
func (db *DB) SetConfiguredWorktreeMappings(machine string, rules []worktree.Rule) {
	db.configuredWorktrees.Store(newConfiguredWorktreeMappings(machine, rules))
	db.bumpWorktreeMappingVersion()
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
	db.bumpWorktreeMappingVersion()
}

// WorktreeMappingVersion returns a monotonic counter that increments whenever
// stored or configured worktree mappings change on this DB handle.
func (db *DB) WorktreeMappingVersion() uint64 {
	return db.worktreeMappingVersion.Load()
}

func (db *DB) bumpWorktreeMappingVersion() {
	db.worktreeMappingVersion.Add(1)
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
