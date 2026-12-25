package db

import (
	"regexp"
	"slices"
	"strings"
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
// through folded indexes. A neighboring mark can change the letter at either
// edge (и followed by U+0306 is й), so an edge other than an ASCII letter or
// digit is dropped. The mirrors fold the result themselves: their fold differs
// from textmatch's on some characters, such as ligatures.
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
	if literal != "" && !plain(literal[0]) {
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
		if !plain(literal[i]) {
			literal = literal[:i]
		}
	}
	return literal
}

// The mirrors write textmatch.Fold with server built-ins, so their indexes can
// hold the result: decompose, narrow full-width letters and digits, drop the
// accents of Latin and Greek letters and the diaeresis of ё, lowercase, map the
// letters lowercasing keeps apart, and recompose.
const (
	// foldAccented matches the Latin and Greek letters that lose their marks.
	foldAccented = "A-Za-z\u00c0-\u00d6\u00d8-\u00f6\u00f8-\u02af\u0370-\u0373" +
		"\u0376\u0377\u037b-\u037d\u037f\u0386\u0388-\u03ff\u1d00-\u1dbf" +
		"\u1e00-\u1fbc\u1fc2-\u1fcc\u1fd0-\u1fdb\u1fe0-\u1fec\u1ff2-\u1ffc" +
		"\u2c60-\u2c7f\ua720-\ua7ff\uab30-\uab6f"
	// foldMarks matches the combining marks written over those letters.
	foldMarks = "\u0300-\u036f\u1ab0-\u1aff\u1dc0-\u1dff\u20d0-\u20dc\u20e1" +
		"\u20e5-\u20f0\ufe20-\ufe2f"
	foldAccentPattern    = "([" + foldAccented + "])[" + foldMarks + "]+"
	foldDiaeresisPattern = "([\u0415\u0435][" + foldMarks + "]*)\u0308"
	foldLetters          = "øđłςſµϐϑϕϖϰϱϵ"
	foldLettersTo        = "odlσsμβθφπκρε"
)

var foldWide, foldNarrow = func() (string, string) {
	var wide, narrow strings.Builder
	for _, r := range [][2]rune{{'0', '9'}, {'A', 'Z'}, {'a', 'z'}} {
		for c := r[0]; c <= r[1]; c++ {
			wide.WriteRune(c - '!' + '！')
			narrow.WriteRune(c)
		}
	}
	return wide.String(), narrow.String()
}()

func postgresFoldSQL(expr string) string {
	return "normalize(replace(translate(lower(regexp_replace(regexp_replace(" +
		"translate(normalize(" + expr + ", NFD), '" + foldWide + "', '" + foldNarrow + "'), " +
		"'" + foldAccentPattern + "', '\\1', 'g'), " +
		"'" + foldDiaeresisPattern + "', '\\1', 'g') COLLATE \"und-x-icu\"), " +
		"'" + foldLetters + "', '" + foldLettersTo + "'), 'ß', 'ss'), NFC)"
}

var (
	foldAccentRegexp    = regexp.MustCompile(foldAccentPattern)
	foldDiaeresisRegexp = regexp.MustCompile(foldDiaeresisPattern)
)

// mirrorFold takes the same steps as postgresFoldSQL and ClickHouseFoldSQL, for
// query words bound into a mirror's patterns.
func mirrorFold(word string) string {
	word = strings.Map(func(r rune) rune {
		if strings.ContainsRune(foldWide, r) {
			return r - '！' + '!'
		}
		return r
	}, norm.NFD.String(word))
	word = foldAccentRegexp.ReplaceAllString(word, "$1")
	word = foldDiaeresisRegexp.ReplaceAllString(word, "$1")
	word = strings.Map(func(r rune) rune {
		if i := slices.Index([]rune(foldLetters), r); i >= 0 {
			return []rune(foldLettersTo)[i]
		}
		return r
	}, strings.ToLower(word))
	return norm.NFC.String(strings.ReplaceAll(word, "ß", "ss"))
}

// ClickHouseFoldSQL wraps a ClickHouse text expression in the fold. Its search
// predicates and skip indexes must use the same expression.
func ClickHouseFoldSQL(expr string) string {
	return "normalizeUTF8NFC(replaceAll(translateUTF8(lowerUTF8(replaceRegexpAll(replaceRegexpAll(" +
		"translateUTF8(normalizeUTF8NFD(toValidUTF8(" + expr + ")), '" + foldWide + "', '" + foldNarrow + "'), " +
		"'" + foldAccentPattern + "', '\\\\1'), " +
		"'" + foldDiaeresisPattern + "', '\\\\1')), " +
		"'" + foldLetters + "', '" + foldLettersTo + "'), 'ß', 'ss'))"
}
