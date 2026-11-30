package parser

import (
	"context"
	"io"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/stringutil"
)

func readPersistedToolResultBytes(reader io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(reader, maxPersistedToolResultSize+1))
}

// readPersistedToolResultText reads a saved tool output from f and returns it
// as persistedToolResultText does. The file is read straight into the string,
// which is sized from the file's length, so an output of several megabytes is
// allocated once.
func readPersistedToolResultText(ctx context.Context, f *os.File) (string, error) {
	var text strings.Builder
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		text.Grow(int(min(info.Size(), maxPersistedToolResultSize+1)))
	}
	r := io.LimitReader(ctxio.Reader{Context: ctx, Reader: f}, maxPersistedToolResultSize+1)
	if _, err := io.Copy(&text, r); err != nil {
		return "", err
	}
	return markTruncatedPersistedToolResult(text.String()), nil
}

const persistedToolResultTruncatedSuffix = "\n\n[agentsview: persisted tool result truncated at 16 MiB]"

// markTruncatedPersistedToolResult cuts text to maxPersistedToolResultSize and
// appends a marker when it was longer.
func markTruncatedPersistedToolResult(text string) string {
	if len(text) <= maxPersistedToolResultSize {
		return text
	}
	return stringutil.SafeTruncate(text, maxPersistedToolResultSize) +
		persistedToolResultTruncatedSuffix
}

func persistedToolResultText(b []byte) string {
	return markTruncatedPersistedToolResult(string(b))
}
