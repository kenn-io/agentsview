//go:build !darwin

package filewatch

func newWatchBackend(excludes []string) (Backend, error) {
	return newFSNotifyBackend(excludes)
}
