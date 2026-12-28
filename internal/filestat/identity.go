//go:build unix

// Package filestat reads file attributes that os.FileInfo does not expose on
// every system: a stable identity and the metadata change time.
package filestat

import (
	"os"
	"syscall"

	"go.kenn.io/agentsview/internal/volumeid"
)

// Identity extracts inode and device numbers from a
// file's stat info on Unix systems. Returns zeros if the
// stat data is unavailable in the expected form.
func Identity(_ string, info os.FileInfo) (inode, device int64) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(stat.Ino), int64(volumeid.Stable(stat.Dev))
	}
	return 0, 0
}
