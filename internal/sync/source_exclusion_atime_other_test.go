//go:build !linux

package sync_test

import "testing"

func testExcludedCodexIndexOutsideRootIsNotRead(t *testing.T) {
	t.Skip("access time check requires Linux")
}
