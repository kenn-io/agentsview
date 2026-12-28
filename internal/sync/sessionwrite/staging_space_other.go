//go:build !linux && !darwin && !windows

package sessionwrite

// stagingDirFreeBytes fails open on platforms without a capacity query;
// CreateTemp reports real failures.
func stagingDirFreeBytes(string) (uint64, bool, error) {
	return 0, false, nil
}
