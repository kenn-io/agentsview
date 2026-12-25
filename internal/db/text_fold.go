package db

import (
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/unicode/norm"
)

// Ordinary text matches under textmatch's rule. Tool input and output ignore
// case only, and regex and literal searches match as typed.

// TextSpan locates pattern in ordinary text and returns the byte range of the
// whole letters that matched.
func TextSpan(text, pattern string) (int, int, bool) {
	start, end, _ := textmatch.Find(text, pattern, true)
	if start < 0 {
		return 0, 0, false
	}
	return start, end, true
}

// SourceSpan locates pattern in a content match's body, by the rule of the
// location the match came from.
func SourceSpan(location, text, pattern string) (int, int, bool) {
	if location == "tool_input" || location == "tool_result" {
		return stringutil.CaseInsensitiveSpan(text, pattern)
	}
	return TextSpan(text, pattern)
}

// FoldedLiteral returns textmatch.Fold of TrimmedLiteral(literal), for SQLite,
// whose folded indexes are written by textmatch.
func FoldedLiteral(literal string) string {
	return textmatch.Fold(TrimmedLiteral(literal))
}

// TrimmedLiteral returns the part of an as-typed literal whose fold every folded
// text holding the literal also holds, for narrowing a regex or literal search
// through folded indexes. A neighbor can change some edge characters (и
// followed by U+0306 is й), so those are dropped. The mirrors fold the result
// themselves: their fold differs from textmatch's on some characters, such as
// ligatures.
func TrimmedLiteral(literal string) string {
	plain := func(c byte) bool {
		return c < utf8.RuneSelf && (unicode.IsLetter(rune(c)) || unicode.IsDigit(rune(c)))
	}
	// startsLetter reports whether s begins a letter that the text before it
	// cannot change.
	startsLetter := func(s string) bool {
		r, _ := utf8.DecodeRuneInString(s)
		return !unicode.Is(unicode.M, r) && norm.NFC.PropertiesString(s).BoundaryBefore()
	}
	if literal != "" && !startsLetter(literal) {
		_, n := utf8.DecodeRuneInString(literal)
		for n < len(literal) && !startsLetter(literal[n:]) {
			_, size := utf8.DecodeRuneInString(literal[n:])
			n += size
		}
		literal = literal[n:]
	}
	if literal != "" {
		i := len(literal)
		for i > 0 {
			_, size := utf8.DecodeLastRuneInString(literal[:i])
			i -= size
			if startsLetter(literal[i:]) {
				break
			}
		}
		// The last character decides: a mark after it can reorder ahead of it.
		r, _ := utf8.DecodeLastRuneInString(literal)
		if !plain(literal[len(literal)-1]) && !norm.NFC.PropertiesString(string(r)).BoundaryAfter() {
			literal = literal[:i]
		}
	}
	return literal
}
