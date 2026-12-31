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
	if filepath.Base(candidate) != filepath.Base(current) || isCompressedCodexRolloutPath(candidate) {
		return false, false
	}
	cand, candOK := lastRolloutTime(candidate)
	curr, currOK := lastRolloutTime(current)
	if !candOK || !currOK || cand.Equal(curr) {
		return false, false
	}
	return cand.After(curr), true
}

// lastRolloutTime returns the time of the last complete record in a rollout.
func lastRolloutTime(path string) (time.Time, bool) {
	file, err := os.Open(path)
	if err != nil {
		return time.Time{}, false
	}
	defer file.Close()
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return time.Time{}, false
	}
	tail := make([]byte, min(size, rolloutTailSize))
	if _, err := file.ReadAt(tail, size-int64(len(tail))); err != nil {
		return time.Time{}, false
	}
	for _, line := range slices.Backward(bytes.Split(tail, []byte("\n"))) {
		if !gjson.ValidBytes(line) {
			continue
		}
		if at := parser.ParseTimestamp(gjson.GetBytes(line, "timestamp").Str); !at.IsZero() {
			return at, true
		}
	}
	return time.Time{}, false
}
