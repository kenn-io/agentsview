//go:build fts5

package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/testdata/usagefixture"
)

func TestUsageDayTotalsFiltersMatchLegacy(t *testing.T) {
	t.Parallel()
	db.CheckUsageDayTotalsFiltersMatchLegacy(t, usagefixture.SeedPage(t, 32))
}

func TestUsageTopSessionsMatchLegacy(t *testing.T) {
	t.Parallel()
	db.CheckUsageTopSessionsMatchLegacy(t, usagefixture.SeedPage(t, 32))
}

func TestUsageTopSessionsBoundedGroupMembers(t *testing.T) {
	t.Parallel()
	const sessions = 30
	database, filter, _ := usagefixture.SeedJournal(t, sessions, 1)
	db.CheckUsageTopSessionsBoundedGroupMembers(t, database, filter, sessions)
}
