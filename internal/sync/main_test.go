package sync

import (
	"os"
	"testing"
)

// PageSizeForTest is the reconciliation page size while this package's tests
// run. A small page lets a few sources span several pages.
const PageSizeForTest = 16

func TestMain(m *testing.M) {
	reconciliationPageSize = PageSizeForTest
	pollScanPageSize = PageSizeForTest
	os.Exit(m.Run())
}
