package projectdb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/worktree"
)

func TestConfiguredAndArchiveWorktreeMappingPrecedence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	root := filepath.ToSlash(t.TempDir())
	d.SetConfiguredWorktreeMappings(coretest.DefaultMachine, []worktree.Rule{
		{PathPrefix: root, Layout: worktree.LayoutPattern, Pattern: "{repo}.*"},
		{PathPrefix: root + "/same.dev", Layout: worktree.LayoutExplicit, Project: "configured_same"},
		{PathPrefix: root + "/disabled.dev", Layout: worktree.LayoutExplicit, Project: "configured_disabled"},
		{PathPrefix: root + "/short.dev/nested", Layout: worktree.LayoutExplicit, Project: "configured_longer"},
	})
	for _, rule := range []db.WorktreeProjectMapping{
		{PathPrefix: root + "/same.dev", Project: "archive_same", Enabled: true},
		{PathPrefix: root + "/disabled.dev", Project: "archive_disabled", Enabled: false},
		{PathPrefix: root + "/short.dev", Project: "archive_shorter", Enabled: true},
		{PathPrefix: root + "/long.dev/nested", Project: "archive_longer", Enabled: true},
	} {
		rule.Machine = coretest.DefaultMachine
		_, err := d.CreateWorktreeProjectMapping(ctx, rule)
		require.NoError(t, err)
	}

	for _, tc := range []struct {
		id, suffix, machine, want string
	}{
		{"config only", "/unlisted.dev/feature", coretest.DefaultMachine, "unlisted"},
		{"exact collision", "/same.dev/feature", coretest.DefaultMachine, "archive_same"},
		{"disabled collision", "/disabled.dev/feature", coretest.DefaultMachine, "configured_disabled"},
		{"longer config", "/short.dev/nested/feature", coretest.DefaultMachine, "configured_longer"},
		{"longer archive", "/long.dev/nested/feature", coretest.DefaultMachine, "archive_longer"},
		{"different machine", "/unlisted.dev/feature", "remote", "initial"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			coretest.InsertSession(t, d.DB, tc.id, "initial", func(s *db.Session) {
				s.Machine, s.Cwd = tc.machine, root+tc.suffix
			})
			_, err := d.ApplyWorktreeProjectMappings(ctx, tc.machine)
			require.NoError(t, err)
			row, err := d.GetSession(ctx, tc.id)
			require.NoError(t, err)
			require.NotNil(t, row)
			assert.Equal(t, tc.want, row.Project)
		})
	}

	// The Rules page lists config rules read-only beside archive rules. It
	// never attributes a configured rule's sessions to a shadowed or disabled
	// archive rule, and a config rule an archive rule overrides governs none.
	rules, err := d.ListProjectRules(ctx, coretest.DefaultMachine)
	require.NoError(t, err)
	type ruleKey struct {
		prefix     string
		fromConfig bool
	}
	gotGovernedCounts := map[ruleKey]int{}
	for _, rule := range rules.Rules {
		gotGovernedCounts[ruleKey{rule.PathPrefix[len(root):], rule.FromConfig}] = rule.GovernedSessions
	}
	assert.Equal(t, map[ruleKey]int{
		{"/same.dev", false}: 1, {"/disabled.dev", false}: 0,
		{"/short.dev", false}: 0, {"/long.dev/nested", false}: 1,
		{"", true}: 1, {"/same.dev", true}: 0, {"/disabled.dev", true}: 1,
		{"/short.dev/nested", true}: 1,
	}, gotGovernedCounts)

	inventory, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)
	assert.Equal(t, 5, inventory.GovernedSessions)
	targetingCounts := map[string]int{}
	for _, project := range inventory.Projects {
		targetingCounts[project.Label] = project.EnabledRulesTargeting
	}
	assert.Equal(t, 1, targetingCounts["unlisted"], "the winning pattern rule targets its derived project")
	assert.Zero(t, targetingCounts["initial"])
}

func TestProjectRulesListConfiguredMachineWithoutSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	d.SetConfiguredWorktreeMappings("config-only", []worktree.Rule{
		{PathPrefix: "/code", Layout: worktree.LayoutPattern, Pattern: "{repo}.*"},
	})
	coretest.InsertSession(t, d.DB, "peer-session", "initial", func(s *db.Session) { s.Machine = "peer" })

	rules, err := d.ListProjectRules(ctx, "peer")
	require.NoError(t, err)
	assert.Equal(t, []string{"config-only", "peer"}, rules.Machines)
	assert.Empty(t, rules.Rules)

	rules, err = d.ListProjectRules(ctx, "config-only")
	require.NoError(t, err)
	require.Len(t, rules.Rules, 1)
	assert.True(t, rules.Rules[0].FromConfig)
}
