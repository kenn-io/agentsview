package dbtest

import "testing"

func TestSidebarContinuations(t *testing.T) {
	d := OpenTestDB(t)
	SeedSidebarContinuations(t, d)
	AssertSidebarContinuations(t, d)
}
