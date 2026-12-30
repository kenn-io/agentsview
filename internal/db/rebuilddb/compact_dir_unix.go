//go:build !windows

package rebuilddb

import (
	"errors"
	"os"

	"go.kenn.io/kit/atomicfile"
)

func linkStagedFile(source, target string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("link source is not a regular file")
	}
	return os.Link(source, target)
}

// replaceInstalledFile atomically installs source over target on Unix. Both
// paths are required to be on the same filesystem by the caller.
func replaceInstalledFile(source, target string) error {
	return atomicfile.Replace(source, target)
}
