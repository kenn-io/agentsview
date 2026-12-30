//go:build !windows

package sync

import (
	"fmt"
	"io/fs"
	"os"

	"go.kenn.io/agentsview/internal/filestat"
)

// pollScanFileSignature follows only file links admitted by scanPollRoots.
func pollScanFileSignature(path string, entry fs.DirEntry) (pollScanSignature, error) {
	var info fs.FileInfo
	var err error
	if entry.Type()&fs.ModeSymlink != 0 {
		info, err = os.Stat(path)
	} else {
		info, err = entry.Info()
	}
	if err != nil {
		return pollScanSignature{}, err
	}
	if !info.Mode().IsRegular() {
		return pollScanSignature{}, fmt.Errorf("%w: non-regular file %s", errPollScanIneligible, path)
	}
	return pollScanSignatureFromInfo(path, info)
}

// Without change times an equal-size rewrite with restored mtime is invisible.
func pollScanSignatureFromInfo(path string, info fs.FileInfo) (pollScanSignature, error) {
	ctime, ok := filestat.ChangeTime(path, info)
	if !ok {
		return pollScanSignature{}, fmt.Errorf("%w: no change time", errPollScanIneligible)
	}
	inode, device := filestat.Identity(path, info)
	return pollScanSignature{
		size: info.Size(), mtime: info.ModTime().UnixNano(), ctime: ctime,
		inode: inode, device: device,
	}, nil
}

func readPollScanDirectory(path string) ([]fs.DirEntry, error) {
	return os.ReadDir(path)
}
