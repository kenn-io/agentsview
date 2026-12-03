package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/atomicfile"
)

// writeConfigFileAtomically publishes a complete config, leaving the old file
// intact if staging or replacement fails. Callers hold the config lock.
func writeConfigFileAtomically(path string, data []byte) error {
	return stageAndReplaceConfig(path, data, atomicfile.Replace)
}

func stageAndReplaceConfig(path string, data []byte, replace func(string, string) error) (err error) {
	target, info, err := resolveConfigTarget(path)
	if err != nil {
		return err
	}
	dir, _ := filepath.Split(target)
	if dir == "" {
		dir = "."
	}
	mode := os.FileMode(0o600)
	if info != nil {
		// Rename checks the parent directory, not whether the existing file
		// is writable. Open without truncating to preserve that check.
		file, err := os.OpenFile(target, os.O_WRONLY, 0)
		if err != nil {
			return fmt.Errorf("opening config target for writing: %w", err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("closing config target: %w", err)
		}
		mode = info.Mode().Perm()
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating config directory: %w", err)
		}
		// Creating a parent can expose an existing entry through '..'.
		// This data was prepared before that entry could be read; refuse
		// to replace it, including if it is the config symlink itself.
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("config target %q appeared after creating its directory: %w", target, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rechecking config target: %w", err)
		}
	}
	temp, err := os.CreateTemp(dir, ".config.toml.*")
	if err != nil {
		return fmt.Errorf("creating temporary config: %w", err)
	}
	defer func() {
		if err == nil {
			return // The rename consumed the temporary file.
		}
		if closeErr := temp.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
		if removeErr := os.Remove(temp.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()

	if _, err := temp.Write(data); err != nil {
		return fmt.Errorf("writing temporary config: %w", err)
	}
	if err := temp.Chmod(mode); err != nil {
		return fmt.Errorf("setting temporary config permissions: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("syncing temporary config: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("closing temporary config: %w", err)
	}
	if err := replace(temp.Name(), target); err != nil {
		return fmt.Errorf("replacing config: %w", err)
	}
	return nil
}

// resolveConfigTarget follows final-component symlinks without requiring the
// last target to exist. It returns nil file info for a missing target. A hop
// limit also catches loops with path aliases.
func resolveConfigTarget(path string) (string, os.FileInfo, error) {
	const maxLinkHops = 40
	for hops := range maxLinkHops + 1 {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if _, name := filepath.Split(path); name == "" {
				return "", nil, fmt.Errorf("config target %q has no file name", path)
			}
			return path, nil, nil
		}
		if err != nil {
			return "", nil, fmt.Errorf("inspecting config target: %w", err)
		}
		if info.Mode().IsRegular() {
			return path, info, nil
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return "", nil, fmt.Errorf("config target %q is not a regular file", path)
		}
		if hops == maxLinkHops {
			break
		}
		path, err = configLinkDestination(path)
		if err != nil {
			return "", nil, fmt.Errorf("resolving config link: %w", err)
		}
	}
	return "", nil, fmt.Errorf("too many symlink hops resolving config target %q", path)
}

func configLinkDestination(path string) (string, error) {
	dest, err := os.Readlink(path)
	if err != nil || filepath.IsAbs(dest) {
		return dest, err
	}
	parent, _ := filepath.Split(path)
	if parent == "" {
		parent = "."
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	if os.IsPathSeparator(dest[0]) {
		// Windows also supports destinations rooted on the link's volume.
		return filepath.VolumeName(parent) + dest, nil
	}
	// Keep '..' in the destination until the filesystem has resolved the
	// preceding components, which can themselves be symlinks.
	if !os.IsPathSeparator(parent[len(parent)-1]) {
		parent += string(filepath.Separator)
	}
	return parent + dest, nil
}
