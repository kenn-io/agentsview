package projectdb

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ProjectRule is one worktree mapping rule plus its provenance and current
// governed-session count. Rule identity across archives is
// (SourceArchiveID, Machine, PathPrefix), not the embedded
// WorktreeProjectMapping's ID/CreatedAt: those fields are local-archive-only
// conveniences populated from the SQLite rules table. When this type is
// served from a PostgreSQL or ClickHouse replica, the replica tables carry neither
// column, so ID is zero and CreatedAt is empty — mirrors are read-only, so
// id-based mutations (enable/disable/delete) never apply there anyway.
type ProjectRule struct {
	db.WorktreeProjectMapping
	SourceArchiveID  string `json:"source_archive_id"`
	GovernedSessions int    `json:"governed_sessions"`
	// FromConfig marks a read-only rule declared in config.toml. It has no ID;
	// edit the file to change it.
	FromConfig bool `json:"from_config,omitempty"`
}

// ProjectRules is the full rules read for one machine: every rule for that
// machine (enabled and disabled) plus the machine typeahead list.
type ProjectRules struct {
	Machine  string        `json:"machine"`
	Machines []string      `json:"machines"`
	Rules    []ProjectRule `json:"rules"`
}

// ListProjectRules lists every worktree mapping rule for machine, enabled
// and disabled, each annotated with its current governed-session count.
// Disabled rules always report zero governed sessions since only enabled
// rules enter the evaluator. The machine list retains the typeahead
// contract of worktreeMappingsResponse.Machines: every machine with a live
// session, unioned with every machine that has a stored mapping, regardless
// of the machine argument.
func (store *Project) ListProjectRules(ctx context.Context, machine string) (ProjectRules, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	machine = strings.TrimSpace(machine)

	machines, err := store.ListWorktreeProjectMappingMachines(ctx)
	if err != nil {
		return ProjectRules{}, fmt.Errorf("listing project rule machines: %w", err)
	}

	mappings, err := store.ListWorktreeProjectMappings(ctx, machine)
	if err != nil {
		return ProjectRules{}, fmt.Errorf("listing project rules: %w", err)
	}

	archiveID, err := store.GetArchiveID(ctx)
	if err != nil {
		return ProjectRules{}, fmt.Errorf("resolving archive id for project rules: %w", err)
	}

	configured := store.ConfiguredMappingsForMachine(machine)
	sessionsByRule, err := store.projectRulesGovernedCounts(ctx, archiveID, machine, mappings)
	if err != nil {
		return ProjectRules{}, err
	}

	rules := make([]ProjectRule, 0, len(mappings)+len(configured))
	for _, m := range mappings {
		rules = append(rules, ProjectRule{WorktreeProjectMapping: m, SourceArchiveID: archiveID})
	}
	for _, m := range configured {
		rules = append(rules, ProjectRule{WorktreeProjectMapping: m, SourceArchiveID: archiveID, FromConfig: true})
	}
	for i, m := range rules {
		// A config rule at the same prefix as an enabled archive rule
		// governs nothing; the evaluator credits the archive rule.
		if m.Enabled && (!m.FromConfig || !hasEnabledMappingAt(mappings, m.PathPrefix)) {
			rules[i].GovernedSessions = sessionsByRule[GovernedRuleKey{
				SourceArchiveID: archiveID,
				Machine:         m.Machine,
				PathPrefix:      m.PathPrefix,
			}]
		}
	}

	return ProjectRules{
		Machine:  machine,
		Machines: machines,
		Rules:    rules,
	}, nil
}

// projectRulesGovernedCounts evaluates the machine's enabled rules against
// its visible sessions and returns the resulting per-rule governed counts.
// It reuses projectInventoryCandidateRows (project_inventory.go) for the
// candidate-row assembly rather than duplicating that query.
func (store *Project) projectRulesGovernedCounts(
	ctx context.Context, archiveID, machine string, mappings []db.WorktreeProjectMapping,
) (map[GovernedRuleKey]int, error) {
	effective := store.MergeConfiguredWorktreeMappings(machine, mappings)
	if !slices.ContainsFunc(effective, func(m db.WorktreeProjectMapping) bool { return m.Enabled }) {
		return nil, nil
	}

	candidates, err := store.projectInventoryCandidateRows(
		ctx, archiveID, map[string]struct{}{machine: {}},
	)
	if err != nil {
		return nil, err
	}

	eval := EvaluateGovernedSessions(
		[]ArchiveMappings{{SourceArchiveID: archiveID, Mappings: effective}},
		candidates,
	)
	return eval.SessionsByRule, nil
}

func hasEnabledMappingAt(mappings []db.WorktreeProjectMapping, prefix string) bool {
	return slices.ContainsFunc(mappings, func(m db.WorktreeProjectMapping) bool {
		return m.Enabled && db.NormalizedMappingPath(m.PathPrefix) == prefix
	})
}
