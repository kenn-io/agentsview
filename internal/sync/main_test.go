package sync

import (
	"os"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
)

// PageSizeForTest is the reconciliation page size while this package's tests
// run. A small page lets a few sources span several pages.
const PageSizeForTest = 16

func TestMain(m *testing.M) {
	testutil.SetPinnedZone()
	reconciliationPageSize = PageSizeForTest
	pollScanPageSize = PageSizeForTest
	parser.SetOmnigentChangePageSizeForTest(PageSizeForTest / 2)
	db.WatchReconcileSourcePageSize = PageSizeForTest
	os.Exit(m.Run())
}
