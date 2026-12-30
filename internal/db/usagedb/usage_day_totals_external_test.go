//go:build fts5

package usagedb_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/db/usagedb/testdata/usagefixture"
)

func TestUsageDayTotalsFiltersMatchLegacy(t *testing.T) {
	t.Parallel()
	database := usagedb.New(usagefixture.Open(t))
	usagefixture.SeedPage(t, database, 32)
	usagedb.CheckUsageDayTotalsFiltersMatchLegacy(t, database)
}

func TestUsageTopSessionsMatchLegacy(t *testing.T) {
	t.Parallel()
	database := usagedb.New(usagefixture.Open(t))
	usagefixture.SeedPage(t, database, 32)
	usagedb.CheckUsageTopSessionsMatchLegacy(t, database)
}

func TestUsageTopSessionsBoundedGroupMembers(t *testing.T) {
	t.Parallel()
	const sessions = 30
	database := usagedb.New(usagefixture.Open(t))
	filter, _ := usagefixture.SeedJournal(t, database, sessions, 1)
	usagedb.CheckUsageTopSessionsBoundedGroupMembers(t, database, filter, sessions)
}
