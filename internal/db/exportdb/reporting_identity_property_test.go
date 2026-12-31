//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package exportdb

import (
	"maps"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"hegel.dev/go/hegel"
)

func TestReportingProjectEvidenceRootConsensus(t *testing.T) {
	t.Parallel()
	hegel.Test(t, func(ht *hegel.T) {
		repository := hegel.Draw(ht, hegel.SampledFrom([]export.ProjectIdentity{
			{Key: "p1:local", Kind: export.ProjectKindMachineRoot, RepositoryKey: "repo1:local"},
			{Key: "p1:remote", Kind: export.ProjectKindGitRemote, RepositoryKey: "repo1:remote", NormalizedRemote: "example.com/team/api"},
		}))
		// Draw IDs in insertion order independently of which checkout each session used.
		ids := hegel.Draw(ht, hegel.UniqueLists(hegel.Integers(0, 99)).MinSize(1).MaxSize(8))
		contributors := map[string]bool{}
		sessions := map[string]activity.SessionMeta{}
		projects := map[string]export.ProjectMapEntry{"api": {ProjectKey: "pl1:api"}}
		references := map[string]export.ProjectReference{}
		beforeReferences := map[string]export.ProjectReference{}
		roots := map[string]bool{}
		for _, n := range ids {
			id := "session-" + strconv.Itoa(n)
			identity := repository
			identity.RootKey = hegel.Draw(ht, hegel.SampledFrom([]string{"r1:main", "r1:linked", ""}))
			roots[identity.RootKey] = true
			contributors[id] = true
			sessions[id] = activity.SessionMeta{SessionID: id, Project: "api"}
			ref := export.ProjectReference{
				ProjectKey: "pl1:api", DisplayLabel: "api",
				Resolution: export.ProjectResolutionResolved, Identity: &identity,
			}
			references[id] = ref
			ref.Identity = new(identity)
			beforeReferences[id] = ref
		}

		want := repository
		if want.Kind == export.ProjectKindMachineRoot && len(roots) == 1 {
			for root := range roots {
				want.RootKey = root
			}
		}
		beforeContributors := maps.Clone(contributors)
		beforeSessions := maps.Clone(sessions)
		beforeProjects := maps.Clone(projects)
		got := reportingProjectEvidence(contributors, sessions, projects, references, nil)
		assert.Equal(ht, map[string]export.ProjectMapEntry{
			"pl1:api": {DisplayLabel: "api", Resolution: export.ProjectResolutionResolved, Identity: &want},
		}, got)
		assert.Equal(ht, beforeReferences, references)
		assert.Equal(ht, beforeContributors, contributors)
		assert.Equal(ht, beforeSessions, sessions)
		assert.Equal(ht, beforeProjects, projects)
	}, hegel.WithTestCases(500), hegel.WithDatabase(""))
}
