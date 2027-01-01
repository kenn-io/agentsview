package parser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/tidwall/gjson"
)

const contextCheckInterval = 256

func ContextErrEvery(ctx context.Context, index int) error {
	if index%contextCheckInterval == 0 {
		return ctx.Err()
	}
	return nil
}

// CountingReader wraps an io.Reader and counts bytes read.
type CountingReader struct {
	Ctx context.Context
	R   io.Reader
	N   int64
}

func (cr *CountingReader) Read(p []byte) (int, error) {
	if cr.Ctx != nil {
		if err := cr.Ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := cr.R.Read(p)
	cr.N += int64(n)
	return n, err
}

// LineReader reads JSONL files line by line, skipping lines that
// exceed maxLen rather than aborting. The buffer starts small and
// grows on demand up to maxLen. After iteration, call Err() to
// check for I/O errors (as opposed to normal EOF) and SkippedLines()
// to count records the caller never saw.
type LineReader struct {
	r            *bufio.Reader
	cr           *CountingReader
	maxLen       int
	buf          []byte
	err          error
	BytesRead    int64 // total bytes consumed (from CountingReader)
	Terminated   bool  // the returned line ended with a newline
	skippedLines int   // oversized records dropped before reaching the caller
}

const maxPooledLineBufferSize = 256 << 10

var lineReaderPool = sync.Pool{
	New: func() any {
		cr := new(CountingReader)
		return &LineReader{
			r:  bufio.NewReaderSize(cr, InitialScanBufSize),
			cr: cr,
		}
	},
}

func NewLineReader(r io.Reader, maxLen int) *LineReader {
	return NewLineReaderContext(context.Background(), r, maxLen)
}

func NewLineReaderContext(
	ctx context.Context, r io.Reader, maxLen int,
) *LineReader {
	lr := lineReaderPool.Get().(*LineReader)
	lr.cr.Ctx = ctx
	lr.cr.R = r
	lr.cr.N = 0
	lr.r.Reset(lr.cr)
	lr.maxLen = maxLen
	lr.buf = lr.buf[:0]
	lr.err = nil
	lr.BytesRead = 0
	lr.Terminated = false
	lr.skippedLines = 0
	return lr
}

func ReleaseLineReader(lr *LineReader) {
	// Do not let an exceptional long line pin a multi-megabyte backing
	// array. sync.Pool may discard the remaining workspace at any GC.
	if cap(lr.buf) > maxPooledLineBufferSize {
		lr.buf = nil
	} else {
		lr.buf = lr.buf[:0]
	}
	lr.r.Reset(nil)
	lr.cr.Ctx = nil
	lr.cr.R = nil
	lr.cr.N = 0
	lr.maxLen = 0
	lr.err = nil
	lr.BytesRead = 0
	lr.Terminated = false
	lr.skippedLines = 0
	lineReaderPool.Put(lr)
}

// Next returns the next line (without trailing newline) and true,
// or ("", false) at EOF or read error. After the loop, call Err()
// to distinguish EOF from I/O failure.
func (lr *LineReader) Next() (string, bool) {
	line, ok := lr.NextBytes()
	if !ok {
		return "", false
	}
	return string(line), true
}

// NextBytes returns the next line as storage borrowed from the reader. The
// bytes remain valid only until the next call. Callers that retain a line must
// copy it; callers that only classify or discard it can avoid allocating a
// string proportional to the source record.
func (lr *LineReader) NextBytes() ([]byte, bool) {
	for {
		line, err := lr.ReadLineBytes()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				lr.err = err
			}
			return nil, false
		}
		if len(line) != 0 {
			return line, true
		}
		// Empty line or skipped oversized line — continue.
	}
}

// Err returns the first non-EOF read error encountered, or nil.
func (lr *LineReader) Err() error {
	return lr.err
}

// SkippedLines returns how many records the reader dropped without
// returning them, because they exceeded maxLen or nest too deep. Blank lines are not
// counted. Session parsers add this to ParsedSession.MalformedLines so
// a session that lost records does not look complete; parsers that
// require complete input reject the source when it is nonzero.
func (lr *LineReader) SkippedLines() int {
	return lr.skippedLines
}

// readLine reads a full line, returning "" for blank/oversized
// lines and a non-nil error only at EOF or read failure.
// updateBytesRead computes total bytes consumed by
// subtracting any buffered-but-not-consumed data from the
// CountingReader total.
func (lr *LineReader) updateBytesRead() {
	if lr.cr != nil {
		lr.BytesRead = lr.cr.N - int64(lr.r.Buffered())
	}
}

func (lr *LineReader) ReadLineBytes() ([]byte, error) {
	start := lr.BytesRead
	lr.Terminated = false
	lr.buf = lr.buf[:0]
	oversized := false

	for {
		chunk, isPrefix, err := lr.r.ReadLine()
		if err != nil {
			if len(lr.buf) > 0 && err == io.EOF {
				lr.updateBytesRead()
				break
			}
			return nil, err
		}

		if oversized {
			if !isPrefix {
				lr.updateBytesRead()
				return nil, nil // done skipping
			}
			continue
		}

		// ReadLine's common case is a complete line backed by the
		// bufio.Reader buffer. Convert it directly instead of allocating
		// a second InitialScanBufSize scratch buffer for every file.
		if len(lr.buf) == 0 && !isPrefix {
			lr.updateBytesRead()
			lr.Terminated = lr.BytesRead-start > int64(len(chunk))
			if len(chunk) > lr.maxLen {
				lr.skippedLines++
				return nil, nil
			}
			return chunk, nil
		}

		if need := len(lr.buf) + len(chunk); need > cap(lr.buf) {
			// Double the buffer. append grows a large slice by a quarter,
			// which reallocated about five times a multi-megabyte line's
			// length for each file.
			nextCap := max(cap(lr.buf)*2, need, InitialScanBufSize)
			if lr.maxLen > 0 && nextCap > lr.maxLen+1 {
				nextCap = max(lr.maxLen+1, need)
			}
			grown := make([]byte, len(lr.buf), nextCap)
			copy(grown, lr.buf)
			lr.buf = grown
		}
		lr.buf = append(lr.buf, chunk...)

		if len(lr.buf) > lr.maxLen {
			lr.skippedLines++
			oversized = true
			lr.buf = lr.buf[:0]
			if !isPrefix {
				lr.updateBytesRead()
				return nil, nil
			}
			continue
		}

		if !isPrefix {
			lr.updateBytesRead()
			break
		}
	}

	if NestsTooDeep(lr.buf) {
		lr.skippedLines++
		return nil, nil
	}
	lr.Terminated = lr.BytesRead-start > int64(len(lr.buf))
	return lr.buf, nil
}

// The JSON validator calls itself for each nested array or object, and a line
// with millions of them ends the process with a stack overflow. Shorter lines
// cannot nest deep enough.
const (
	NestingCheckBytes = 1 << 20
	MaxJSONNesting    = 100_000
)

// Guard readers outside lineReader and JSON decoded from quoted strings.
func ValidJSONBytes(data []byte) bool {
	return !NestsTooDeep(data) && gjson.ValidBytes(data)
}

func ValidJSONText(s string) bool {
	return !NestsTooDeep(s) && gjson.Valid(s)
}

func NestsTooDeep[T string | []byte](line T) bool {
	if len(line) <= NestingCheckBytes {
		return false
	}
	depth := 0
	inString := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++
		case '"':
			inString = !inString
		case '[', '{':
			if !inString {
				if depth++; depth > MaxJSONNesting {
					return true
				}
			}
		case ']', '}':
			if !inString {
				depth--
			}
		}
	}
	return false
}

// RecoverTrailingJSONObjectsBytes extracts one or more complete JSON objects
// from the end of a malformed JSONL line, such as a complete message appended
// directly after a cut-off entry when a write stopped mid-line without a
// newline. Returns nil when no complete trailing JSON object can be recovered.
//
// Lines whose trailing value is a syntactically valid prefix of an unclosed
// JSON container, or whose candidate object immediately follows ':', '[', or
// ',' (value/element position inside an unclosed outer container), are
// intentionally left unsplit so nested subagent or tool payloads inside
// truncated outer envelopes are never promoted to top-level transcript records.
//
// Call this only after the full line has already failed JSON validation so
// valid lines pay zero scanning cost.
func RecoverTrailingJSONObjectsBytes(line []byte) [][]byte {
	rest := bytes.TrimSpace(line)
	if len(rest) < 2 || rest[len(rest)-1] != '}' {
		return nil
	}
	truncated, errOff := truncatedJSONPrefixOffset(rest)
	if truncated {
		return nil
	}
	var recovered [][]byte
	for len(rest) >= 2 && rest[len(rest)-1] == '}' {
		// Re-check truncation only when peeling reaches or passes the first
		// syntax error; any longer prefix fails at the exact same offset and
		// cannot be a valid truncated container prefix, keeping multi-record
		// recovery O(N).
		if errOff >= 0 && int64(len(rest)) <= errOff {
			truncated, errOff = truncatedJSONPrefixOffset(rest)
			if truncated {
				break
			}
		}
		start := findTrailingJSONObjectStart(rest)
		if start <= 0 {
			if start == 0 && len(recovered) > 0 && bytes.IndexByte(rest, ':') > 0 && ValidJSONBytes(rest) {
				recovered = append(recovered, rest)
			}
			break
		}
		prefix := bytes.TrimSpace(rest[:start])
		if len(prefix) > 0 {
			switch prefix[len(prefix)-1] {
			case ':', '[', ',':
				if !endsInsideInterruptedJSONString(prefix) {
					rest = nil
					continue
				}
			}
		}
		cand := rest[start:]
		if bytes.IndexByte(cand, ':') <= 0 || !ValidJSONBytes(cand) {
			break
		}
		recovered = append(recovered, cand)
		rest = prefix
	}
	if len(recovered) == 0 {
		return nil
	}
	slices.Reverse(recovered)
	return recovered
}

// truncatedJSONPrefixOffset reports whether data consists of zero or more
// complete JSON values followed by a syntactically valid prefix of a JSON
// value that stopped with unclosed containers (for example a single JSON
// object missing its final closing '}', or a complete record concatenated with
// a truncated progress envelope ending at a nested object). Splitting such a
// line would falsely extract a nested sub-object as a top-level transcript
// record.
//
// When truncated is false, errOff is the byte offset of the first syntax error
// in data, or -1 if data decoded cleanly to EOF as a sequence of complete JSON
// values.
func truncatedJSONPrefixOffset(data []byte) (truncated bool, errOff int64) {
	dec := jsontext.NewDecoder(
		bytes.NewReader(data),
		jsontext.AllowDuplicateNames(true),
		jsontext.AllowInvalidUTF8(true),
	)
	for {
		_, err := dec.ReadToken()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, -1
			}
			if dec.StackDepth() > 0 && errors.Is(err, io.ErrUnexpectedEOF) {
				return true, dec.InputOffset()
			}
			return false, dec.InputOffset()
		}
	}
}

// endsInsideInterruptedJSONString reports whether prefix ends inside an
// unclosed JSON string literal rather than at a structural delimiter (':',
// '[', or ','). When an earlier interrupted write precedes another truncated
// object on the same line, it resynchronizes at subsequent '{' boundaries up
// to a small constant bound so nested-object protection holds in O(N) time.
func endsInsideInterruptedJSONString(prefix []byte) bool {
	sub := prefix
	for range 8 {
		dec := jsontext.NewDecoder(
			bytes.NewReader(sub),
			jsontext.AllowDuplicateNames(true),
			jsontext.AllowInvalidUTF8(true),
		)
		resynced := false
		for {
			kind := dec.PeekKind()
			_, err := dec.ReadToken()
			if err == nil {
				continue
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return kind == '"'
			}
			if errors.Is(err, io.EOF) {
				return false
			}
			errOff := int(dec.InputOffset())
			next := -1
			if errOff > 0 && errOff <= len(sub) {
				if lb := bytes.LastIndexByte(sub[:errOff], '{'); lb > 0 {
					next = lb
				}
			}
			if next < 0 && errOff < len(sub) {
				if nb := bytes.IndexByte(sub[errOff:], '{'); nb >= 0 {
					next = errOff + nb
				}
			}
			if next <= 0 {
				return false
			}
			sub = sub[next:]
			resynced = true
			break
		}
		if !resynced {
			return false
		}
	}
	return false
}

// RecoverTrailingJSONObjects is the string counterpart of
// RecoverTrailingJSONObjectsBytes.
func RecoverTrailingJSONObjects(line string) []string {
	raw := RecoverTrailingJSONObjectsBytes([]byte(line))
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, len(raw))
	for i, b := range raw {
		out[i] = string(b)
	}
	return out
}

// findTrailingJSONObjectStart scans backward from the closing '}' at the end
// of s to locate its matching opening '{' outside JSON string literals.
// Returns -1 when braces do not balance.
func findTrailingJSONObjectStart(s []byte) int {
	depth := 0
	inString := false
	for i, c := range slices.Backward(s) {
		if inString {
			if c == '"' {
				bs := 0
				for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
					bs++
				}
				if bs%2 == 0 {
					inString = false
				}
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '}':
			depth++
		case '{':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// ReadJSONLFrom opens a JSONL file, seeks to offset, and
// calls fn for each valid JSON line. Returns the number of
// bytes consumed (relative to offset) and any I/O error. The
// returned byte count covers only complete lines, so callers
// can use offset+consumed as a safe resume point even if the
// file had a partially written line at EOF.
func ReadJSONLFrom(
	ctx context.Context, path string, offset int64, fn func(line string),
) (consumed int64, err error) {
	consumed, _, err = ReadJSONLFromCounting(ctx, path, offset, 0, fn)
	return consumed, err
}

// ReadJSONLFromCounting also reports skipped oversized records. A positive
// limit stops the read at that absolute file offset.
func ReadJSONLFromCounting(
	ctx context.Context, path string, offset, limit int64, fn func(line string),
) (consumed int64, skipped int, err error) {
	return readJSONLFromCounting(ctx, path, offset, limit, false, fn)
}

// ReadJSONLFull scans a complete JSONL file from offset 0, recovering complete
// trailing JSON objects from damaged lines even when the final line lacks a
// trailing newline. Use ReadJSONLFrom when incremental resume offsets matter.
func ReadJSONLFull(
	ctx context.Context, path string, fn func(line string),
) error {
	_, _, err := readJSONLFromCounting(ctx, path, 0, 0, true, fn)
	return err
}

// ReadJSONLFullCounting is ReadJSONLFull with skipped-oversized-line reporting.
func ReadJSONLFullCounting(
	ctx context.Context, path string, fn func(line string),
) (skipped int, err error) {
	_, skipped, err = readJSONLFromCounting(ctx, path, 0, 0, true, fn)
	return skipped, err
}

func readJSONLFromCounting(
	ctx context.Context, path string, offset, limit int64,
	recoverUnterminatedEOF bool, fn func(line string),
) (consumed int64, skipped int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	var source io.Reader = f
	if limit > 0 {
		source = io.NewSectionReader(f, offset, max(limit-offset, 0))
	} else if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, 0, fmt.Errorf(
			"seek %s to %d: %w", path, offset, err,
		)
	}

	lr := NewLineReaderContext(ctx, source, MaxLineSize)
	defer ReleaseLineReader(lr)
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if gjson.Valid(line) {
			fn(line)
			// Track offset through last valid JSON line
			// so partial lines at EOF are not skipped.
			consumed = lr.BytesRead
		} else if lr.Terminated || recoverUnterminatedEOF {
			if recovered := RecoverTrailingJSONObjects(line); len(recovered) > 0 {
				for _, rec := range recovered {
					fn(rec)
				}
				if lr.Terminated {
					consumed = lr.BytesRead
				}
			}
		}
	}
	return consumed, lr.SkippedLines(), lr.Err()
}

const InitialScanBufSize = 64 * 1024 // 64KB

const MaxLineSize = 64 * 1024 * 1024 // 64MB

// FileEndsWithNewline returns true when the byte at size-1
// is '\n'. Used to distinguish a fully-flushed final line
// from a truncated write. Empty files return true (no
// dangling content).
func FileEndsWithNewline(f *os.File, size int64) bool {
	if size <= 0 {
		return true
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], size-1); err != nil {
		return false
	}
	return b[0] == '\n'
}
