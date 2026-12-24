package parser

import (
	"bytes"
	"errors"
	"os"
)

// claudeSplitScanChunk bounds one backward read while locating the run.
const claudeSplitScanChunk = 64 << 10

var errClaudeSplitWindow = errors.New("claude split scan exceeds window")

// claudeBackwardReader yields complete records from the end of a region
// of a file. Each chunk of the region is read once; the line currently
// assembled is read separately, so a record that spans a chunk boundary
// is returned whole.
type claudeBackwardReader struct {
	f     *os.File
	pos   int64 // exclusive end of the region not yet returned
	floor int64
	buf   []byte
	lo    int64 // file offset of buf[0]
}

// prev returns the complete line ending immediately before pos. The
// second result is the line's start offset.
func (r *claudeBackwardReader) prev() ([]byte, int64, bool, error) {
	if r.pos <= r.floor {
		if r.floor > 0 {
			return nil, 0, false, errClaudeSplitWindow
		}
		return nil, 0, false, nil
	}
	for {
		if r.buf != nil && r.pos > r.lo {
			limit := min(int64(len(r.buf)), r.pos-r.lo)
			if idx := bytes.LastIndexByte(r.buf[:limit], '\n'); idx >= 0 {
				newline := r.lo + int64(idx)
				line, err := r.line(newline+1, r.pos)
				if err != nil {
					return nil, 0, false, err
				}
				r.pos = newline
				return line, newline + 1, true, nil
			}
			if r.lo == r.floor {
				if r.floor > 0 {
					return nil, 0, false, errClaudeSplitWindow
				}
				line, err := r.line(0, r.pos)
				if err != nil {
					return nil, 0, false, err
				}
				r.pos = 0
				return line, 0, true, nil
			}
		}
		hi := r.pos
		if r.buf != nil {
			hi = r.lo
		}
		lo := max(r.floor, hi-claudeSplitScanChunk)
		buf := make([]byte, hi-lo)
		if _, err := r.f.ReadAt(buf, lo); err != nil {
			return nil, 0, false, err
		}
		r.buf, r.lo = buf, lo
	}
}

func (r *claudeBackwardReader) line(start, end int64) ([]byte, error) {
	line := make([]byte, end-start)
	if len(line) == 0 {
		return line, nil
	}
	if _, err := r.f.ReadAt(line, start); err != nil {
		return nil, err
	}
	return line, nil
}
