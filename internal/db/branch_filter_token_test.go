package db_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func branchInfoForTest(project, branch string) db.BranchInfo {
	return db.BranchInfo{
		Project: project,
		Branch:  branch,
		Token:   db.EncodeBranchFilterToken(project, branch),
	}
}

func TestSplitBranchFilterTokens(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []db.BranchInfo
	}{
		{"empty", "", []db.BranchInfo{}},
		{
			name: "round trip single",
			in:   db.EncodeBranchFilterToken("alpha", "main"),
			want: []db.BranchInfo{branchInfoForTest("alpha", "main")},
		},
		{
			name: "multiple",
			in: coretest.EncodeBranchFilterTokensForTest(
				db.BranchInfo{Project: "alpha", Branch: "feat/x"},
				db.BranchInfo{Project: "beta", Branch: "main"},
			),
			want: []db.BranchInfo{
				branchInfoForTest("alpha", "feat/x"),
				branchInfoForTest("beta", "main"),
			},
		},
		{
			name: "comma in branch name round-trips",
			in:   db.EncodeBranchFilterToken("proj", "wip,test"),
			want: []db.BranchInfo{branchInfoForTest("proj", "wip,test")},
		},
		{
			name: "drops blank and separator-less tokens",
			in:   db.BranchListSep + db.EncodeBranchFilterToken("alpha", "main") + db.BranchListSep + "noseparator",
			want: []db.BranchInfo{branchInfoForTest("alpha", "main")},
		},
		{
			name: "empty branch component survives",
			in:   db.EncodeBranchFilterToken("alpha", ""),
			want: []db.BranchInfo{branchInfoForTest("alpha", "")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, db.SplitBranchFilterTokens(tt.in))
		})
	}
}

func TestIntersectBranchFilterTokens(t *testing.T) {
	tests := []struct {
		name, left, right, want string
	}{
		{"empty left applies right", "", "main", "main"},
		{"empty right applies left", "main\x1edev", "", "main\x1edev"},
		{"plain names", "main\x1edev", "dev\x1efeature", "dev"},
		{"plain name keeps the narrower pair", "main", "alpha\x1fmain", "alpha\x1fmain"},
		{"pair keeps itself against a plain name", "alpha\x1fmain", "main", "alpha\x1fmain"},
		{"same pair", "alpha\x1fmain", "alpha\x1fmain", "alpha\x1fmain"},
		{"same branch in another project", "alpha\x1fmain", "beta\x1fmain", db.NoBranchMatchToken},
		{
			"plain name matches every project",
			"main", "alpha\x1fmain\x1ebeta\x1fmain",
			"alpha\x1fmain\x1ebeta\x1fmain",
		},
		{"no-branch token matches an empty pair", "\x1dno_branch", "alpha\x1f", "alpha\x1f"},
		// A token can name the empty project. That is one project, not all.
		{"empty project is not another project", "\x1fmain", "alpha\x1fmain", db.NoBranchMatchToken},
		{"plain name narrows to the empty project", "main", "\x1fmain", "\x1fmain"},
		{"no overlap fails closed", "main", "dev", db.NoBranchMatchToken},
		{"existing no-match stays closed", db.NoBranchMatchToken, "main", db.NoBranchMatchToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, db.IntersectBranchFilterTokens(tt.left, tt.right))
		})
	}
}

func TestBranchFilterToken(t *testing.T) {
	t.Parallel()
	tok, err := db.BranchFilterToken("proj", "")
	require.NoError(t, err)
	assert.Empty(t, tok, "empty branch means no filter")

	_, err = db.BranchFilterToken("", "main")
	require.ErrorIs(t, err, db.ErrBranchWithoutProject)

	tok, err = db.BranchFilterToken("proj", "main")
	require.NoError(t, err)
	assert.Equal(t, db.EncodeBranchFilterToken("proj", "main"), tok)
}

// SQLite caps expression depth at 1000, and a flat OR chain parses
// left-deep, one level per branch. The predicate must nest as a balanced
// tree so a long branch list stays within the cap.
func TestBranchPairPredicateNestsAsBalancedTree(t *testing.T) {
	t.Parallel()
	tokens := make([]db.BranchInfo, 0, 8)
	for i := range 8 {
		tokens = append(tokens, branchInfoForTest("proj-a", "branch-"+strconv.Itoa(i)))
	}
	pred := db.BranchPairPredicate("project", "git_branch",
		coretest.EncodeBranchFilterTokensForTest(tokens...),
		func(string) string { return "?" })

	depth, deepest := 0, 0
	for _, r := range pred {
		switch r {
		case '(':
			depth++
			deepest = max(deepest, depth)
		case ')':
			depth--
		}
	}
	// Eight pairs nest three OR levels deep, plus each pair's own parentheses.
	assert.Equal(t, 4, deepest, pred)
	assert.Equal(t, 8, strings.Count(pred, "git_branch = ?"))
}
