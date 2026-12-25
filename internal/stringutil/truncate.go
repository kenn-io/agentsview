// Package stringutil provides shared string operations.
package stringutil

import (
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"go.kenn.io/kit/textcut"
)

// TruncateRunes keeps the whole characters of s that fit in maxRunes Unicode
// code points, adding suffix only when text is removed. The nonnegative limit
// excludes the suffix.
func TruncateRunes(s string, maxRunes int, suffix string) string {
	if prefix := textcut.PrefixRunes(s, maxRunes); len(prefix) < len(s) {
		return prefix + suffix
	}
	return s
}

// RuneWindow returns the whole characters of s that lie within the width code
// points following its first lead code points. To end on a whole character, s
// must run at least one code point past the window unless the text ends there.
func RuneWindow(s string, lead, width int) string {
	from := 0
	for chars := graphemes.FromString(s); lead > 0 && chars.Next(); from = chars.End() {
		lead -= utf8.RuneCountInString(chars.Value())
	}
	// lead is now negative by what a character straddling the start took.
	return textcut.PrefixRunes(s[from:], width+min(lead, 0))
}
