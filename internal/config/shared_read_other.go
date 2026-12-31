//go:build !windows

package config

import "os"

func readSharedFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func openSharedFile(path string) (*os.File, error) {
	return os.Open(path)
}
