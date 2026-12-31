package activity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveLaunchersUsesKnownRunsAndCountsInteractiveAncestors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runs     []SessionMeta
		selected map[string]bool
		waiting  map[string]string
		examined []string
	}{
		{name: "interactive", runs: []SessionMeta{{SessionID: "root"}, {SessionID: "middle", IsSubagent: true, IsLaunched: true, ParentSessionID: "root"}, {SessionID: "child", IsSubagent: true, IsLaunched: true, ParentSessionID: "middle"}}, selected: map[string]bool{"root": true, "child": true}, waiting: map[string]string{"child": "root", "middle": "root"}, examined: []string{"middle", "root"}},
		{name: "native", runs: []SessionMeta{{SessionID: "root"}, {SessionID: "middle", IsSubagent: true, ParentSessionID: "root"}, {SessionID: "child", IsSubagent: true, IsLaunched: true, ParentSessionID: "middle"}}, selected: map[string]bool{"root": true, "child": true}, waiting: map[string]string{}, examined: []string{"middle"}},
		{name: "automated", runs: []SessionMeta{{SessionID: "parent", IsAutomated: true}, {SessionID: "run", IsSubagent: true, IsLaunched: true, ParentSessionID: "parent"}}, selected: map[string]bool{"parent": true, "run": true}, waiting: map[string]string{}, examined: []string{"parent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveLaunchers(t.Context(), tc.runs, tc.selected, func(context.Context, []string) ([]Launcher, error) {
				require.FailNow(t, "known ancestors must not be loaded again")
				return nil, nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.waiting, got.Waiting)
			assert.Equal(t, tc.examined, got.Examined)
		})
	}
}

func TestResolveLaunchersParentTitles(t *testing.T) {
	t.Run("resolves direct, loaded, and nested parent titles with cycle guard", func(t *testing.T) {
		runs := []SessionMeta{
			{SessionID: "in-range-parent", ExplicitTitle: "In-range parent"},
			{SessionID: "direct-child", IsSubagent: true, NeedsParentTitle: true, ParentSessionID: "in-range-parent"},
			{SessionID: "external-child", IsSubagent: true, NeedsParentTitle: true, ParentSessionID: "external-parent"},
			{SessionID: "nested-leaf", IsSubagent: true, NeedsParentTitle: true, ParentSessionID: "unnamed-mid"},
			{SessionID: "deleted-mid-leaf", IsSubagent: true, NeedsParentTitle: true, IsLaunched: true, ParentSessionID: "deleted-mid"},
			{SessionID: "named-child", ExplicitTitle: "Own title", IsSubagent: true, ParentSessionID: "in-range-parent"},
			{SessionID: "orphan-child", IsSubagent: true, NeedsParentTitle: true, ParentSessionID: "deleted-parent"},
			{SessionID: "cycle-a", IsSubagent: true, NeedsParentTitle: true, ParentSessionID: "cycle-b"},
			{SessionID: "cycle-b", IsSubagent: true, NeedsParentTitle: true, ParentSessionID: "cycle-a"},
		}
		store := map[string]Launcher{
			"external-parent": {ID: "external-parent", ExplicitTitle: "External parent"},
			"unnamed-mid":     {ID: "unnamed-mid", IsSubagent: true, ParentSessionID: "root-named"},
			"deleted-mid":     {ID: "deleted-mid", ExplicitTitle: "Deleted mid title", IsDeleted: true, IsSubagent: true, IsLaunched: true, ParentSessionID: "root-named"},
			"root-named":      {ID: "root-named", ExplicitTitle: "Root ancestor", MatchesFilter: true},
		}
		var loadedBatches [][]string
		got, err := ResolveLaunchers(t.Context(), runs, map[string]bool{}, func(_ context.Context, ids []string) ([]Launcher, error) {
			loadedBatches = append(loadedBatches, append([]string(nil), ids...))
			var out []Launcher
			for _, id := range ids {
				if row, ok := store[id]; ok {
					out = append(out, row)
				}
			}
			return out, nil
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"direct-child":     "In-range parent",
			"external-child":   "External parent",
			"nested-leaf":      "Root ancestor",
			"deleted-mid-leaf": "Root ancestor",
		}, got.ParentTitles)
		assert.Empty(t, got.Waiting, "deleted intermediate must not bridge launcher waiting")
		assert.Contains(t, got.Examined, "in-range-parent")
		assert.Contains(t, got.Examined, "external-parent")
		assert.Contains(t, got.Examined, "unnamed-mid")
		assert.Contains(t, got.Examined, "deleted-mid")
		assert.Contains(t, got.Examined, "root-named")
		assert.Contains(t, got.Examined, "deleted-parent")
		assert.Len(t, loadedBatches, 2)
	})
}
