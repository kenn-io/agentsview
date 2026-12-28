package sessionwrite

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func openTestDB(tb testing.TB) *db.DB {
	tb.Helper()
	return dbtest.OpenTestDB(tb)
}
