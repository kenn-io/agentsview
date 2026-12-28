package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitizeTerminal(t *testing.T) {
	const englandFlag = "🏴\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "removes colors and bidi overrides",
			in:   "\x1b[31mred\x1b[0m report.\u202etxt",
			want: "red report.txt",
		},
		{
			name: "plain text",
			in:   "hello world",
			want: "hello world",
		},
		{
			name: "newline and tab preserved; CR stripped",
			in:   "line1\nline2\ttab\rcr",
			want: "line1\nline2\ttabcr",
		},
		{
			// Bare \r on a TTY returns the cursor to column 0
			// and lets later text overwrite earlier output —
			// a spoofing vector even without ANSI escapes.
			name: "strips bare CR to block overwrite attacks",
			in:   "safe output\rEVIL",
			want: "safe outputEVIL",
		},
		{
			// CRLF from Windows-style sources collapses to LF;
			// terminals treat \n alone as a newline so display
			// still looks right.
			name: "CRLF collapses to LF",
			in:   "line1\r\nline2",
			want: "line1\nline2",
		},
		{
			name: "strips trailing ESC",
			in:   "safe\x1b",
			want: "safe",
		},
		{
			name: "strips ANSI CSI (cursor up)",
			in:   "before\x1b[1Aoverwritten",
			want: "beforeoverwritten",
		},
		{
			name: "strips OSC 8 hyperlink escape",
			in:   "click \x1b]8;;https://evil.example\x1b\\me\x1b]8;;\x1b\\",
			want: "click me",
		},
		{
			// BEL (0x07) is a C0 control and also dropped.
			name: "strips OSC 52 clipboard escape",
			in:   "benign \x1b]52;c;ZXZpbA==\x07 end",
			want: "benign  end",
		},
		{
			name: "strips title-set OSC 2",
			in:   "\x1b]2;rm -rf /\x07after",
			want: "after",
		},
		{
			name: "strips NUL and DEL",
			in:   "a\x00b\x7fc",
			want: "abc",
		},
		{
			name: "replaces invalid UTF-8",
			in:   "x\x80y\x9fz",
			want: "x\ufffdy\ufffdz",
		},
		{
			name: "preserves multibyte UTF-8",
			in:   "héllo 日本語 😀",
			want: "héllo 日本語 😀",
		},
		{
			name: "preserves emoji joiners, Persian non-joiners, and England flag tags",
			in:   "👩\u200d💻 می\u200cروم " + englandFlag,
			want: "👩\u200d💻 می\u200cروم " + englandFlag,
		},
		{
			name: "empty string",
			in:   "",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeTerminal(tc.in)
			assert.Equal(t, tc.want, got,
				"sanitizeTerminal(%q)", tc.in)
			// Post-condition: no ESC byte or NUL in output.
			assert.False(t, strings.ContainsRune(got, 0x1b),
				"output still contains ESC: %q", got)
			assert.False(t, strings.ContainsRune(got, 0),
				"output still contains NUL: %q", got)
		})
	}
}
