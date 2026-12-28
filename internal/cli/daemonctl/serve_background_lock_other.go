//go:build !windows

package daemonctl

func backgroundLaunchLockErrorMeansContention(error) bool {
	return false
}
