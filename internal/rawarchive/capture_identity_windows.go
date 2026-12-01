package rawarchive

import (
	"os"

	"golang.org/x/sys/windows"
)

// Go's Windows directory entries lack file IDs when the volume does not
// report object ID support. Handle-based stats still provide file IDs. A walk
// of root stays on its volume: mount points are reparse points it skips.
func directoryIdentityUnavailable(root *os.Root) (bool, error) {
	dir, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	var flags uint32
	err = windows.GetVolumeInformationByHandle(windows.Handle(dir.Fd()), nil, 0, nil, nil, &flags, nil, 0)
	return flags&windows.FILE_SUPPORTS_OBJECT_IDS == 0, err
}
