package parser

import (
	"context"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/kit/textcut"
)

// ReadPersistedToolResultText reads a saved tool output from f and returns it
// as MarkTruncatedPersistedToolResult cuts it. The file is read straight into
// the string, which is sized from the file's length, so an output of several
// megabytes is allocated once. limit is at most maxSize, and reads stop one rune
// past it, so the cut sees a whole rune after the cap.
func ReadPersistedToolResultText(ctx context.Context, f *os.File, limit int64, maxSize int) (string, bool, error) {
	var text strings.Builder
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		text.Grow(int(min(info.Size(), limit+utf8.UTFMax)))
	}
	r := io.LimitReader(ctxio.Reader{Context: ctx, Reader: f}, limit+utf8.UTFMax)
	if _, err := io.Copy(&text, r); err != nil {
		return "", false, err
	}
	return capPersistedToolResultText(text.String(), limit, maxSize)
}

// capPersistedToolResultText applies the maxSize cap to text read up to limit.
// Text that outgrew a limit below the cap is unresolved: cutting it would store
// partial content as the whole output.
func capPersistedToolResultText(text string, limit int64, maxSize int) (string, bool, error) {
	if int64(len(text)) > limit && limit < int64(maxSize) {
		return "", false, nil
	}
	return MarkTruncatedPersistedToolResult(text, maxSize), true, nil
}

const persistedToolResultTruncatedSuffix = "\n\n[agentsview: persisted tool result truncated at 16 MiB]"

// MarkTruncatedPersistedToolResult cuts text to maxSize bytes and
// appends a marker when it was longer.
func MarkTruncatedPersistedToolResult(text string, maxSize int) string {
	if len(text) <= maxSize {
		return text
	}
	return textcut.PrefixBytes(text, maxSize) +
		persistedToolResultTruncatedSuffix
}

// PersistedOutputUnresolvedKey marks a tool_result block, within the line
// resolveClaudePersistedToolResultsContext rewrites, whose persistedOutputPath
// side file genuinely failed to resolve. ParseToolResult reads it to set
// ParsedToolResult.PersistedOutputUnresolved and it never reaches ContentRaw,
// since it sits beside "content" on the block, not inside it.
const PersistedOutputUnresolvedKey = "_persistedOutputUnresolved"

const MaxPersistedToolResultSize = 16 * 1024 * 1024 // 16MB
