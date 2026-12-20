package config

import "io"

// readReplaceableFile reads a snapshot without blocking an atomic settings save.
func readReplaceableFile(path string) ([]byte, error) {
	file, err := openReplaceableFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}
