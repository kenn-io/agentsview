package codex

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// rolloutTailSize is how much of a rollout's end is searched for its last
// record. Longer records are rare and leave the choice to the other rules.
const rolloutTailSize = 256 << 10

// LaterRolloutCopy reports whether candidate goes on later than current, for two
// files with one name, such as a rollout and its backup. Neither the size nor
// the file time shows that: `codex migrate-rollouts` shortens a rollout, and a
// backup can be touched at any time. compared is false when the copies end at
// the same time or cannot be read.
func LaterRolloutCopy(candidate, current string) (later, compared bool) {
	if filepath.Base(candidate) != filepath.Base(current) {
		return false, false
	}
	if isCompressedCodexRolloutPath(candidate) && sameFileSize(candidate, current) {
		// A mirrored folder can hold a copy of every rollout. Do not unpack
		// those that have not changed.
		return false, false
	}
	cand, candOK := lastRolloutTime(candidate)
	curr, currOK := lastRolloutTime(current)
	if !candOK || !currOK || cand.Equal(curr) {
		return false, false
	}
	return cand.After(curr), true
}

func sameFileSize(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	if err != nil {
		return false
	}
	return first.Size() == second.Size()
}

// rolloutTail returns the end of a rollout, unpacked.
func rolloutTail(path string) ([]byte, error) {
	if isCompressedCodexRolloutPath(path) {
		lines, err := openCodexRolloutLines(path)
		if err != nil {
			return nil, err
		}
		defer lines.Close()
		var previous, last []byte
		for {
			chunk, err := io.ReadAll(io.LimitReader(lines, rolloutTailSize))
			if err != nil {
				return nil, err
			}
			if len(chunk) == 0 {
				return append(previous, last...), nil
			}
			previous, last = last, chunk
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	tail := make([]byte, min(info.Size(), rolloutTailSize))
	_, err = file.ReadAt(tail, info.Size()-int64(len(tail)))
	return tail, err
}

// lastRolloutTime returns the time of the last complete record in a rollout.
func lastRolloutTime(path string) (time.Time, bool) {
	tail, err := rolloutTail(path)
	if err != nil {
		return time.Time{}, false
	}
	for _, line := range slices.Backward(bytes.Split(tail, []byte("\n"))) {
		if gjson.ValidBytes(line) {
			if at := parser.ParseTimestamp(gjson.GetBytes(line, "timestamp").Str); !at.IsZero() {
				return at, true
			}
			continue
		}
		for _, rec := range slices.Backward(parser.RecoverTrailingJSONObjectsBytes(line)) {
			if at := parser.ParseTimestamp(gjson.GetBytes(rec, "timestamp").Str); !at.IsZero() {
				return at, true
			}
		}
	}
	return time.Time{}, false
}
