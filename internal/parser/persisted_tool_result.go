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

const persistedToolResultTruncatedSuffix = "\n\n[agentsview: persisted tool result truncated at 16 MiB]"

func persistedToolResultPrefix(b []byte) string {
	if len(b) > maxPersistedToolResultSize {
		return stringutil.SafeTruncate(string(b), maxPersistedToolResultSize)
	}
	return string(b)
}

// persistedToolResultBytes is persistedToolResultText without the copy into a
// string. The truncation marker may be written into b's spare capacity, so the
// caller must not use b afterward.
func persistedToolResultBytes(b []byte) []byte {
	if len(b) <= maxPersistedToolResultSize {
		return b
	}
	return append(
		stringutil.SafeTruncate(b, maxPersistedToolResultSize),
		persistedToolResultTruncatedSuffix...,
	)
}

func persistedToolResultText(b []byte) string {
	if len(b) > maxPersistedToolResultSize {
		return persistedToolResultPrefix(b) + persistedToolResultTruncatedSuffix
	}
	return string(b)
}
