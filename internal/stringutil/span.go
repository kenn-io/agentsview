package stringutil

import (
	"unicode"
	"unicode/utf8"
)

// CaseInsensitiveSpan returns the byte range of the first match under
// Unicode lowercasing followed by simple case folding.
// Both offsets index the original string because
// lowercasing can change the byte length of the prefix or the match.
func CaseInsensitiveSpan(s, sub string) (int, int, bool) {
	if sub == "" {
		return 0, 0, true
	}
	for i := range s {
		if end, ok := foldPrefixEnd(s, i, sub); ok {
			return i, end, true
		}
	}
	return 0, 0, false
}

// foldPrefixEnd reports whether s[i:] begins with sub under the same rules
// as SQLite substring search and returns the byte offset past the match.
// The two strings are compared rune by rune so a case mapping that changes
// UTF-8 byte length cannot desynchronize the cursors, which is also what
// leaves the returned end on a rune boundary of s.
func foldPrefixEnd(s string, i int, sub string) (int, bool) {
	for _, want := range sub {
		if i >= len(s) {
			return 0, false
		}
		got, size := utf8.DecodeRuneInString(s[i:])
		if got != want && LowerSearchRune(got) != LowerSearchRune(want) {
			return 0, false
		}
		i += size
	}
	return i, true
}

// LowerSearchRune lowercases before folding so dotted I matches i.
func LowerSearchRune(r rune) rune {
	return FoldRune(unicode.ToLower(r))
}

// FoldRune returns the smallest rune in the simple fold cycle.
func FoldRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}
