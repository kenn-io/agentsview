package claude

import (
	"bytes"
	"os"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// ClaudeSplitScanWindow bounds the backward scan and split suffix reparse.
const ClaudeSplitScanWindow = 256 << 10

// claudeSplitRecord classifies one transcript record seen by the
// backward scan.
type claudeSplitRecord int

const (
	// claudeSplitSkip is a record that produces no message, such as an
	// attachment, progress event, or system line. The chunk merge in
	// claudeParseSessionFrom ignores these, so they do not break a run.
	claudeSplitSkip claudeSplitRecord = iota
	// claudeSplitRun is an assistant record sharing the run's message id.
	claudeSplitRun
	// claudeSplitBoundary is a user record or an assistant record with a
	// different message id: the run cannot extend past it.
	claudeSplitBoundary
	// claudeSplitUnknown is a record the scan cannot classify. The
	// caller keeps the whole-transcript fallback.
	claudeSplitUnknown
)

// ClaudeSplitVerdict is the backward scan's answer about the records just
// before a stored offset.
type ClaudeSplitVerdict int

const (
	// ClaudeSplitUnknown means the scan could not classify the records,
	// such as a malformed line; only a whole-transcript parse is safe.
	ClaudeSplitUnknown ClaudeSplitVerdict = iota
	// ClaudeSplitNone means the last message-producing record before the
	// offset is not part of the run, so the full parser would not merge
	// across the offset either and the appended window is a plain append.
	// Parallel tool calls produce this shape: a tool_result user record
	// sits between two assistant records that share message.id.
	ClaudeSplitNone
	// ClaudeSplitFound means the run straddles the offset and starts at
	// the returned byte offset.
	ClaudeSplitFound
)

// ClaudeSplitRunStart reports whether the same-message.id assistant run
// continued after offset already began before it, and where. Claude Code
// writes one API response as several JSONL records that share message.id,
// and a sync that stops inside the run stores only the records it read,
// collapsed into one message. Re-parsing from the run's first record
// reproduces the merge a full parse performs over the whole file.
//
// The scan walks records backwards from offset, skipping records that
// produce no message, and stops at the first record that ends the run.
func ClaudeSplitRunStart(
	path string, offset int64, messageID string,
) (int64, ClaudeSplitVerdict) {
	if offset <= 0 || messageID == "" {
		return 0, ClaudeSplitUnknown
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, ClaudeSplitUnknown
	}
	defer f.Close()

	reader := parser.ClaudeBackwardReader{F: f, Pos: offset, Floor: max(0, offset-ClaudeSplitScanWindow)}
	runStart := int64(-1)
	for {
		line, lineStart, ok, err := reader.Prev()
		if err != nil {
			return 0, ClaudeSplitUnknown
		}
		if !ok {
			break
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		switch claudeSplitRecordClass(line, messageID) {
		case claudeSplitUnknown:
			return 0, ClaudeSplitUnknown
		case claudeSplitRun:
			runStart = lineStart
		case claudeSplitBoundary:
			if runStart < 0 {
				return 0, ClaudeSplitNone
			}
			return runStart, ClaudeSplitFound
		case claudeSplitSkip:
		}
	}
	if runStart < 0 {
		return 0, ClaudeSplitNone
	}
	return runStart, ClaudeSplitFound
}

func claudeSplitRecordClass(line []byte, messageID string) claudeSplitRecord {
	if !parser.ValidJSONBytes(line) {
		return claudeSplitUnknown
	}
	switch gjson.GetBytes(line, "type").Str {
	case "assistant":
		if gjson.GetBytes(line, "message.id").Str == messageID {
			return claudeSplitRun
		}
		return claudeSplitBoundary
	case "user":
		return claudeSplitBoundary
	}
	return claudeSplitSkip
}
