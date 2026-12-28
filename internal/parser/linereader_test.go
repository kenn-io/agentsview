package parser

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestLineReader(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		maxLen      int
		want        []string
		wantSkipped int
	}{
		{
			"normal lines",
			"aaa\nbbb\nccc\n",
			100,
			[]string{"aaa", "bbb", "ccc"},
			0,
		},
		{
			"skips oversized line",
			"short\n" + strings.Repeat("x", 50) + "\nafter\n",
			30,
			[]string{"short", "after"},
			1,
		},
		{
			"all lines oversized",
			strings.Repeat("a", 50) + "\n" +
				strings.Repeat("b", 50) + "\n",
			30,
			nil,
			2,
		},
		{
			"empty input",
			"",
			100,
			nil,
			0,
		},
		{
			"blank lines skipped",
			"aaa\n\n\nbbb\n",
			100,
			[]string{"aaa", "bbb"},
			0,
		},
		{
			"line without trailing newline",
			"aaa\nbbb",
			100,
			[]string{"aaa", "bbb"},
			0,
		},
		{
			"exact limit kept",
			strings.Repeat("x", 30) + "\n",
			30,
			[]string{strings.Repeat("x", 30)},
			0,
		},
		{
			"one over limit skipped",
			strings.Repeat("x", 31) + "\n",
			30,
			nil,
			1,
		},
		{
			"counts each oversized line spanning buffers",
			strings.Repeat("a", InitialScanBufSize*2) + "\nkept\n" +
				strings.Repeat("b", InitialScanBufSize*3) + "\n\n" +
				strings.Repeat("c", 31) + "\nlast",
			30,
			[]string{"kept", "last"},
			3,
		},
		{
			"oversized across buffers without trailing newline",
			strings.Repeat("x", InitialScanBufSize*2),
			30,
			nil,
			1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lr := NewLineReader(
				strings.NewReader(tt.input), tt.maxLen,
			)
			defer ReleaseLineReader(lr)
			var got []string
			for {
				line, ok := lr.Next()
				if !ok {
					break
				}
				got = append(got, line)
			}
			require.NoError(t, lr.Err())
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantSkipped, lr.SkippedLines())
		})
	}
}

func TestLineReaderBytesRead(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  int64
	}{
		{
			"complete lines",
			"aaa\nbbb\n",
			8, // 3+1+3+1
		},
		{
			"no trailing newline",
			"aaa\nbbb",
			7, // 3+1+3 (no newline after bbb)
		},
		{
			"empty",
			"",
			0,
		},
		{
			"single line with newline",
			"hello\n",
			6,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lr := NewLineReader(
				strings.NewReader(tt.input), 100,
			)
			defer ReleaseLineReader(lr)
			for {
				_, ok := lr.Next()
				if !ok {
					break
				}
			}
			assert.Equal(t, tt.want, lr.BytesRead)
		})
	}
}

func TestLineReaderIOError(t *testing.T) {
	t.Parallel()
	ioErr := errors.New("disk read failed")
	r := io.MultiReader(
		strings.NewReader("aaa\nbbb\n"),
		iotest.ErrReader(ioErr),
	)

	lr := NewLineReader(r, 100)
	defer ReleaseLineReader(lr)
	var got []string
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		got = append(got, line)
	}

	require.Len(t, got, 2)
	require.Error(t, lr.Err(), "expected non-nil Err() after I/O failure")
	require.ErrorIs(t, lr.Err(), ioErr)
}

func TestReadJSONLFromCountingCapturedLimit(t *testing.T) {
	t.Parallel()
	first := `{"type":"user","message":"first"}` + "\n"
	second := `{"type":"user","message":"second"}`
	path := testkit.CreateFile(t, "limited.jsonl", first+second)
	var lines []string
	consumed, _, err := ReadJSONLFromCounting(t.Context(), path, int64(len(first)), int64(len(first)+len(second)), func(line string) {
		lines = append(lines, line)
	})
	require.NoError(t, err)
	assert.Equal(t, int64(len(second)), consumed)
	assert.Equal(t, []string{second}, lines)

	lines = nil
	consumed, _, err = ReadJSONLFromCounting(t.Context(), path, int64(len(first)), int64(len(first)+len(second)-1), func(line string) {
		lines = append(lines, line)
	})
	require.NoError(t, err)
	assert.Zero(t, consumed)
	assert.Empty(t, lines)
}

func TestValidJSONTextRefusesExcessiveNesting(t *testing.T) {
	t.Parallel()
	assert.True(t, ValidJSONText(`{"a":[1,"["]}`))
	assert.False(t, ValidJSONText(`{"a":`))
	n := NestingCheckBytes
	assert.False(t, ValidJSONText(strings.Repeat("[", n)+strings.Repeat("]", n)))
}

func TestLineReaderSkipsExcessiveNesting(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat(" ", NestingCheckBytes)
	nested := func(n int) string { return pad + strings.Repeat("[", n) + strings.Repeat("]", n) }
	text := pad + `"` + strings.Repeat(`[{\"`, MaxJSONNesting) + `"`
	lr := NewLineReader(strings.NewReader(strings.Join([]string{nested(MaxJSONNesting + 1), nested(MaxJSONNesting), text, "{}"}, "\n")), MaxLineSize)
	defer ReleaseLineReader(lr)
	var got []int
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		got = append(got, len(line))
	}
	require.NoError(t, lr.Err())
	assert.Equal(t, []int{len(nested(MaxJSONNesting)), len(text), 2}, got)
	assert.Equal(t, 1, lr.SkippedLines())
}
