//go:build !darwin && !linux && !windows

package filestat

import "os"

// ChangeTime returns when the content or metadata of a file last changed, in
// Unix nanoseconds. It reports false when the system does not record it.
func ChangeTime(_ string, _ os.FileInfo) (int64, bool) {
	return 0, false
}
