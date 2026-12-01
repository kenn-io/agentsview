//go:build !windows

package rawarchive

import "os"

func directoryIdentityUnavailable(_ *os.Root) (bool, error) { return false, nil }
