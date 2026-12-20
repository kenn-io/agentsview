//go:build !windows

package config

import "os"

func openReplaceableFile(path string) (*os.File, error) {
	return os.Open(path)
}
