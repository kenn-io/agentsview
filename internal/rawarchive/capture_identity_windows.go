package rawarchive

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Go's Windows directory entries lack file IDs when the volume does not
// report object ID support. Handle-based stats still provide file IDs.
func directoryIdentityUnavailable(root *os.Root, name string) bool {
	dir, err := root.Open(filepath.Dir(name))
	if err != nil {
		return false
	}
	defer dir.Close()
	var flags uint32
	err = windows.GetVolumeInformationByHandle(windows.Handle(dir.Fd()), nil, 0, nil, nil, &flags, nil, 0)
	return err == nil && flags&windows.FILE_SUPPORTS_OBJECT_IDS == 0
}
