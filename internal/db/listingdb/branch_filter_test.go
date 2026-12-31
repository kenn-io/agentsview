package listingdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSearchBranchNames(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "alpha", func(s *db.Session) {
		s.GitBranch = "main"
		s.UserMessageCount = 5
		s.EndedAt = new("2026-06-10T10:00:00Z")
	})
	// Older session on the same pair: MAX() keeps alpha/main at its most
	// recent activity, not this one.
	coretest.InsertSession(t, d.DB, "s1-old", "alpha", func(s *db.Session) {
		s.GitBranch = "main"
		s.UserMessageCount = 5
		s.EndedAt = new("2026-06-01T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "s2", "alpha", func(s *db.Session) {
		s.GitBranch = "feat/x"
		s.UserMessageCount = 5
		s.EndedAt = new("2026-06-12T10:00:00Z")
	})
	// No ended_at: recency falls back to started_at.
	coretest.InsertSession(t, d.DB, "s3", "beta", func(s *db.Session) {
		s.GitBranch = "main"
		s.UserMessageCount = 5
		s.StartedAt = new("2026-06-11T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "s4", "alpha", func(s *db.Session) {
		s.GitBranch = ""
		s.UserMessageCount = 5
		s.EndedAt = new("2026-06-08T10:00:00Z")
	})
	// Same timestamp as s4: the tie breaks alphabetically by pair.
	coretest.InsertSession(t, d.DB, "s5", "gamma", func(s *db.Session) {
		s.GitBranch = "solo"
		s.UserMessageCount = 1
		s.EndedAt = new("2026-06-08T10:00:00Z")
	})

	// Subagent/fork-only pair: visible only under BranchScopeAll, so the
	// activity/usage filter controls can offer branches their rollups count.
	coretest.InsertSession(t, d.DB, "s6", "delta", func(s *db.Session) {
		s.GitBranch = "fork-only"
		s.UserMessageCount = 5
		s.RelationshipType = "fork"
		s.EndedAt = new("2026-06-13T10:00:00Z")
	})

	all, err := d.SearchBranchNames(t.Context(), BranchQuery{
		Scope: db.BranchScopeRoots,
		Limit: 100,
	})
	require.NoError(t, err, "GetBranches includeAll")
	assert.Equal(t, BranchResult{Branches: []BranchOption{
		{Branch: "feat/x"},
		{Branch: "main"},
		{Branch: ""},
		{Branch: "solo"},
	}}, all, "branch names deduplicated by latest activity, empty branch included")

	withForks, err := d.SearchBranchNames(t.Context(), BranchQuery{
		Scope: db.BranchScopeAll,
		Limit: 100,
	})
	require.NoError(t, err, "GetBranches scope all")
	assert.Contains(t, withForks.Branches, BranchOption{Branch: "fork-only"},
		"fork-only branch included when scope is all")

	filtered, err := d.SearchBranchNames(t.Context(), BranchQuery{
		Scope:          db.BranchScopeRoots,
		ExcludeOneShot: true,
		Limit:          100,
	})
	require.NoError(t, err, "GetBranches excludeOneShot")
	assert.NotContains(t, filtered.Branches, BranchOption{Branch: "solo"},
		"one-shot branch excluded when excludeOneShot is set")
}

func TestSearchBranchNamesProjectsSearchAndLimit(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seed := func(id, project, branch, endedAt string) {
		coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
			s.GitBranch = branch
			s.UserMessageCount = 5
			s.EndedAt = new(endedAt)
		})
	}

	seed("alpha-new", "alpha", "feature-new", "2026-06-13T10:00:00Z")
	seed("beta-last", "beta", "feature-last", "2026-06-11T10:00:00Z")
	seed("alpha-shared", "alpha", "feature-shared", "2026-06-10T10:00:00Z")
	seed("beta-shared", "beta", "feature-shared", "2026-06-09T10:00:00Z")
	seed("gamma-shared", "gamma", "feature-shared", "2026-06-20T10:00:00Z")
	seed("beta-miss", "beta", "bugfix", "2026-06-30T10:00:00Z")
	seed("project-name-match", "feature-project", "main", "2026-07-01T10:00:00Z")
	seed("alpha-empty", "alpha", "", "2026-06-08T10:00:00Z")

	got, err := d.SearchBranchNames(t.Context(), BranchQuery{
		Projects: []string{"alpha", "beta", "feature-project"},
		Search:   "FEATURE",
		Limit:    2,
	})
	require.NoError(t, err)
	assert.Equal(t, BranchResult{
		Branches: []BranchOption{{Branch: "feature-new"}, {Branch: "feature-last"}},
		HasMore:  true,
	}, got, "project filter applies before dedupe and recency ordering")

	// Exclusions apply before deduplication: feature-shared survives through
	// beta, and names used only in excluded projects are not offered.
	remaining, err := d.SearchBranchNames(t.Context(), BranchQuery{
		ExcludeProjects: []string{"alpha", "gamma"},
		Search:          "FEATURE",
		Limit:           2,
	})
	require.NoError(t, err)
	assert.Equal(t, BranchResult{
		Branches: []BranchOption{{Branch: "feature-last"}, {Branch: "feature-shared"}},
	}, remaining)

	empty, err := d.SearchBranchNames(t.Context(), BranchQuery{
		Projects: []string{"alpha"},
		Limit:    100,
	})
	require.NoError(t, err)
	assert.Contains(t, empty.Branches, BranchOption{Branch: ""})
}

func TestNormalizeBranchQueryDefaultsAndCapsLimit(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 100, NormalizeBranchQuery(BranchQuery{}).Limit)
	assert.Equal(t, 100, NormalizeBranchQuery(BranchQuery{Limit: 101}).Limit)
	assert.Equal(t, 1, NormalizeBranchQuery(BranchQuery{Limit: 1}).Limit)
}

func TestSessionFilterGitBranchComposite(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "alpha-main", "alpha", func(s *db.Session) {
		s.GitBranch = "main"
	})
	coretest.InsertSession(t, d.DB, "alpha-feat", "alpha", func(s *db.Session) {
		s.GitBranch = "feat/x"
	})
	coretest.InsertSession(t, d.DB, "beta-main", "beta", func(s *db.Session) {
		s.GitBranch = "main"
	})
	coretest.InsertSession(t, d.DB, "alpha-empty", "alpha", func(s *db.Session) {
		s.GitBranch = ""
	})
	coretest.InsertSession(t, d.DB, "alpha-unknown", "alpha", func(s *db.Session) {
		s.GitBranch = "unknown"
	})

	// Filtering by (alpha, main) must not match (beta, main): the grain is
	// (project, branch), so same-named branches across projects stay distinct.
	requireSessions(t, d, db.SessionFilter{
		GitBranch: db.EncodeBranchFilterToken("alpha", "main"),
	}, []string{"alpha-main"})

	requireSessions(t, d, db.SessionFilter{
		GitBranch: coretest.EncodeBranchFilterTokensForTest(
			db.BranchInfo{Project: "alpha", Branch: "feat/x"},
			db.BranchInfo{Project: "beta", Branch: "main"},
		),
	}, []string{"alpha-feat", "beta-main"})

	requireSessions(t, d, db.SessionFilter{
		GitBranch: db.EncodeBranchFilterToken("alpha", ""),
	}, []string{"alpha-empty"})

	requireSessions(t, d, db.SessionFilter{
		GitBranch: db.EncodeBranchFilterToken("alpha", "unknown"),
	}, []string{"alpha-unknown"})
}
