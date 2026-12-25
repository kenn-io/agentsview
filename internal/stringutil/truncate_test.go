package stringutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTruncateRunes(t *testing.T) {
	for _, tt := range []struct {
		name, input  string
		max          int
		suffix, want string
	}{
		{"empty", "", 0, "...", ""},
		{"zero", "abc", 0, "...", "..."},
		{"fits", "hi", 10, "...", "hi"},
		{"exact", "hello", 5, "...", "hello"},
		{"ascii", "hello world", 5, "...", "hello..."},
		{"no suffix", "hello world", 5, "", "hello"},
		{"two-byte", "a\u00e9z", 2, "...", "a\u00e9..."},
		{"three-byte", "\u65e5\u672c\u8a9e", 2, "...", "\u65e5\u672c..."},
		{"four-byte", "a\U0001f642z", 2, "\u2026", "a\U0001f642\u2026"},
		{"multibyte fits", "\u65e5\u672c", 2, "...", "\u65e5\u672c"},
		{"whitespace retained", " abc ", 3, "", " ab"},
		{"combining mark kept", "e\u0301x", 2, "", "e\u0301"},
		{"joined emoji dropped whole", "a\U0001f469\u200d\U0001f4bb", 3, "...", "a..."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, TruncateRunes(tt.input, tt.max, tt.suffix))
		})
	}
}

func TestRuneWindow(t *testing.T) {
	const coder = "\U0001f469\u200d\U0001f4bb"
	for _, tt := range []struct {
		name, input string
		lead, width int
		want        string
	}{
		{"whole text", "abc", 0, 5, "abc"},
		{"window", "abcdef", 2, 3, "cde"},
		{"lead past text", "ab", 5, 3, ""},
		{"start inside a character", coder + "abcd", 1, 4, "ab"},
		{"end inside a character", "ab" + coder, 0, 3, "ab"},
		{"both edges", coder + "ab" + coder, 2, 4, "ab"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RuneWindow(tt.input, tt.lead, tt.width))
		})
	}
}
