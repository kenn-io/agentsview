package sessionwrite

import (
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/dbtest"
)

func openTestDB(tb testing.TB) *archivedb.DB {
	tb.Helper()
	return dbtest.OpenTestDB(tb)
}
