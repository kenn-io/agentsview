// Package textfold writes the mirrors' form of textmatch.Fold.
package textfold

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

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

// Postgres wraps a PostgreSQL text expression in the fold.
func Postgres(expr string) string {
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

// Word takes the same steps as Postgres and ClickHouse, for
// query words bound into a mirror's patterns.
func Word(word string) string {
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

// ClickHouse wraps a ClickHouse text expression in the fold. Its search
// predicates and skip indexes must use the same expression.
func ClickHouse(expr string) string {
	return "normalizeUTF8NFC(replaceAll(translateUTF8(lowerUTF8(replaceRegexpAll(replaceRegexpAll(" +
		"translateUTF8(normalizeUTF8NFD(toValidUTF8(" + expr + ")), '" + foldWide + "', '" + foldNarrow + "'), " +
		"'" + foldAccentPattern + "', '\\\\1'), " +
		"'" + foldDiaeresisPattern + "', '\\\\1')), " +
		"'" + foldLetters + "', '" + foldLettersTo + "'), 'ß', 'ss'))"
}
