package sessionmaterialize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/kit/atomicfile"
)

// errDestinationDiffers marks an existing destination with other bytes, which
// materialize never overwrites.
var errDestinationDiffers = errors.New("destination differs")

type installFile struct {
	path string
	data []byte
}

// publishFiles preflights every destination before publishing in order. Callers
// put the primary transcript last, after all its dependencies.
func publishFiles(ctx context.Context, files []installFile) (changed bool, err error) {
	temps := make([]string, len(files))
	defer func() {
		for _, name := range temps {
			if name != "" {
				_ = os.Remove(name)
			}
		}
		if err != nil && changed {
			err = fmt.Errorf("some files installed; retry to reuse them: %w", err)
		}
	}()
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if same, err := identicalDestination(ctx, file); err != nil {
			return false, err
		} else if same {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file.path), 0o700); err != nil {
			return false, err
		}
		f, err := os.CreateTemp(filepath.Dir(file.path), ".materialize-*")
		if err != nil {
			return false, err
		}
		temps[i] = f.Name()
		_, err = f.Write(file.data)
		if err == nil {
			err = f.Sync()
		}
		err = errors.Join(err, f.Close())
		if err != nil {
			return false, err
		}
	}
	for i, file := range files {
		if temps[i] == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		if err := atomicfile.RenameNoReplace(temps[i], file.path); err != nil {
			if same, cmp := identicalDestination(ctx, file); cmp != nil {
				return changed, cmp
			} else if !same {
				return changed, err
			}
			continue
		}
		changed = true
	}
	return changed, nil
}

func identicalDestination(ctx context.Context, file installFile) (bool, error) {
	info, err := os.Lstat(file.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("destination is not a regular file: %s", file.path)
	}
	same := info.Size() == int64(len(file.data))
	if same {
		if same, err = sameContent(ctx, file); err != nil {
			return false, err
		}
	}
	if !same {
		return false, fmt.Errorf("%w: %s", errDestinationDiffers, file.path)
	}
	return true, nil
}

// sameContent compares the destination in chunks so a re-run does not hold a
// second full copy of each file in memory.
func sameContent(ctx context.Context, file installFile) (bool, error) {
	f, err := os.Open(file.path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := io.LimitReader(ctxio.Reader{Context: ctx, Reader: f}, int64(len(file.data))+1)
	buf := make([]byte, 64<<10)
	want := file.data
	for {
		n, err := r.Read(buf)
		if n > len(want) || !bytes.Equal(buf[:n], want[:n]) {
			return false, nil
		}
		want = want[n:]
		if errors.Is(err, io.EOF) {
			return len(want) == 0, nil
		}
		if err != nil {
			return false, err
		}
	}
}
