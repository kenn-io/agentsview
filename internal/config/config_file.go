package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.kenn.io/kit/atomicfile"
)

// writeConfigFileAtomically publishes a complete config, leaving the old file
// intact if staging or replacement fails. It writes through a symlinked
// config and keeps the existing file's mode. Callers hold the config lock.
func writeConfigFileAtomically(path string, data []byte) error {
	// A rename replaces a read-only file without checking its permission
	// bits. Open it without truncating so a read-only config still fails
	// with a permission error, as os.WriteFile did.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	switch {
	case err == nil:
		if err := file.Close(); err != nil {
			return fmt.Errorf("closing config target: %w", err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("opening config target for writing: %w", err)
	}
	return atomicfile.WriteFile(path, data,
		atomicfile.WithFollowLink(), atomicfile.WithPreserveMode())
}
