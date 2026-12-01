//go:build !windows

package rawarchive

import "os"

func directoryIdentityUnavailable(_ *os.Root, _ string) bool { return false }
