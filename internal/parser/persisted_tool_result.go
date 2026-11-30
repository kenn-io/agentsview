package parser

import (
	"bytes"
	"context"
	"io"
	"os"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/stringutil"
)

func readPersistedToolResultBytes(reader io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(reader, maxPersistedToolResultSize+1))
}

// readPersistedToolResultFileContext reads up to maxPersistedToolResultSize+1
// bytes from f using its stat size to pre-size the buffer and avoid geometric
// growth allocations on multi-MiB sidecar files.
func readPersistedToolResultFileContext(ctx context.Context, f *os.File) ([]byte, error) {
	r := io.LimitReader(ctxio.Reader{Context: ctx, Reader: f}, maxPersistedToolResultSize+1)
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		var buf bytes.Buffer
		buf.Grow(int(min(info.Size(), int64(maxPersistedToolResultSize)+1)) + bytes.MinRead)
		if _, err := buf.ReadFrom(r); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	return io.ReadAll(r)
}

func persistedToolResultPrefix(b []byte) string {
	if len(b) > maxPersistedToolResultSize {
		return stringutil.SafeTruncate(string(b), maxPersistedToolResultSize)
	}
	return string(b)
}

func persistedToolResultText(b []byte) string {
	if len(b) > maxPersistedToolResultSize {
		return persistedToolResultPrefix(b) +
			"\n\n[agentsview: persisted tool result truncated at 16 MiB]"
	}
	return string(b)
}
