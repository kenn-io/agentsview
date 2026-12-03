package parser

import (
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeSplitRunStart(t *testing.T) {
	line := func(s string) string { return s + "\n" }
	user := line(`{"type":"user","uuid":"u1","message":{"content":"hi"}}`)
	run1 := line(`{"type":"assistant","uuid":"a1","message":{"id":"m","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}}`)
	run2 := line(`{"type":"assistant","uuid":"a2","message":{"id":"m","content":[{"type":"tool_use","id":"t2","name":"Read","input":{}}]}}`)
	result := line(`{"type":"user","uuid":"r1","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`)
	attach := line(`{"type":"attachment","uuid":"at1","content":"queued"}`)
	other := line(`{"type":"assistant","uuid":"o1","message":{"id":"m2","content":[{"type":"text","text":"other"}]}}`)
	broken := line(`{"type":"assistant","uuid":"a1"`)
	largeRun := line(`{"type":"assistant","uuid":"a1","message":{"id":"m","content":[{"type":"text","text":"` + strings.Repeat("x", 2*claudeSplitScanChunk) + `"}]}}`)
	oversizedRun := line(`{"type":"assistant","uuid":"a1","message":{"id":"m","content":[{"type":"text","text":"` + strings.Repeat("x", ClaudeSplitScanWindow) + `"}]}}`)

	var long strings.Builder
	long.WriteString(user)
	for range 4096 {
		long.WriteString(line(`{"type":"assistant","uuid":"a` + strings.Repeat("x", 8) +
			`","message":{"id":"m","content":[{"type":"text","text":"` +
			strings.Repeat("y", 40) + `"}]}}`))
	}

	tests := []struct {
		name        string
		stored      []string // records before the sync offset
		appended    []string // records after it
		wantVerdict ClaudeSplitVerdict
		wantStart   int64
	}{
		{
			name:        "run straddles the offset",
			stored:      []string{user, run1},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitFound,
			wantStart:   int64(len(user)),
		},
		{
			name:        "attachment inside the run is skipped",
			stored:      []string{user, run1, attach},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitFound,
			wantStart:   int64(len(user)),
		},
		{
			name:        "run starting at the file start",
			stored:      []string{run1},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitFound,
			wantStart:   0,
		},
		{
			name:        "tool result between parallel tool calls ends the run",
			stored:      []string{user, run1, result},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitNone,
		},
		{
			name:        "different message id before the offset",
			stored:      []string{user, run1, other},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitNone,
		},
		{
			name:        "malformed record",
			stored:      []string{user, broken},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitUnknown,
		},
		{
			name:        "record spans chunks within the window",
			stored:      []string{user, largeRun},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitFound,
			wantStart:   int64(len(user)),
		},
		{
			name:        "record exceeds the scan window",
			stored:      []string{user, oversizedRun},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitUnknown,
		},
		{
			name:        "run exceeds the scan window",
			stored:      []string{long.String()},
			appended:    []string{run2},
			wantVerdict: ClaudeSplitUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := strings.Join(tt.stored, "")
			path := createTestFile(t, "split.jsonl",
				stored+strings.Join(tt.appended, ""))

			start, verdict := ClaudeSplitRunStart(path, int64(len(stored)), "m")
			assert.Equal(t, tt.wantVerdict, verdict)
			if tt.wantVerdict == ClaudeSplitFound {
				assert.Equal(t, tt.wantStart, start)
			}
		})
	}
}

type splitScanCountingReader struct{ reads int }

func (r *splitScanCountingReader) ReadAt(_ []byte, _ int64) (int, error) {
	r.reads++
	return 0, io.EOF
}

func TestClaudeBackwardReaderRejectsOversizedRecordBeforeRead(t *testing.T) {
	source := &splitScanCountingReader{}
	reader := claudeBackwardReader{f: source}
	line, err := reader.line(0, int64(ClaudeSplitScanWindow)+1)
	require.Error(t, err)
	assert.Nil(t, line)
	assert.Zero(t, source.reads)

	reader = claudeBackwardReader{
		f: source, pos: int64(ClaudeSplitScanWindow) + 2, floor: 1, lo: 1,
		buf: make([]byte, claudeSplitScanChunk),
	}
	line, _, ok, err := reader.prev()
	require.Error(t, err)
	assert.False(t, ok)
	assert.Nil(t, line)
	assert.Zero(t, source.reads)
}

type splitScanWindowReader struct {
	lowest int64
	reads  int
}

func (r *splitScanWindowReader) ReadAt(p []byte, offset int64) (int, error) {
	if r.reads == 0 || offset < r.lowest {
		r.lowest = offset
	}
	r.reads++
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestClaudeSplitScanStopsAtWindow(t *testing.T) {
	for _, floor := range []int64{8, claudeSplitScanChunk + 8} {
		t.Run(strconv.FormatInt(floor, 10), func(t *testing.T) {
			source := &splitScanWindowReader{}
			reader := claudeBackwardReader{f: source, pos: floor + ClaudeSplitScanWindow, floor: floor}
			line, _, ok, err := reader.prev()
			require.Error(t, err)
			assert.False(t, ok)
			assert.Nil(t, line)
			assert.Positive(t, source.reads)
			assert.GreaterOrEqual(t, source.lowest, floor)
		})
	}
}
