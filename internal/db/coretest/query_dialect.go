package coretest

import (
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

func NormalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func EncodeBranchFilterTokensForTest(branches ...db.BranchInfo) string {
	tokens := make([]string, 0, len(branches))
	for _, branch := range branches {
		tokens = append(tokens,
			db.EncodeBranchFilterToken(branch.Project, branch.Branch))
	}
	return strings.Join(tokens, db.BranchListSep)
}
